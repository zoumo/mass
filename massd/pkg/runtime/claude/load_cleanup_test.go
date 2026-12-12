package claude

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	agentclaude "github.com/zoumo/agent-sdk-go/agent/claude"

	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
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
	for _, phase := range []string{"recovery-save", "started-marker", "relay-claim", "relay-claim-close-failure"} {
		t.Run(phase, func(t *testing.T) {
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			config, recoveryDir := t.TempDir(), filepath.Join(t.TempDir(), "recovery")
			const id = "11111111-1111-4111-8111-111111111111"
			if phase == "recovery-save" {
				require.NoError(t, os.WriteFile(recoveryDir, []byte("blocks recovery directory creation"), 0o600))
			}
			created, err := (Factory{RecoveryDir: recoveryDir}).New("agent", runtime.Config{"launch": map[string]any{
				"executable": filepath.Join(cwd, "unused-synthetic-peer"),
				"env":        testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": config}),
			}})
			require.NoError(t, err)
			driver := created.(*Driver)
			// The controlled SDK session owns no process or goroutine. Always
			// release the Driver lifetime, including when the panic regression fails.
			t.Cleanup(func() { driver.cancel(); driver.pipe.End(nil) })
			evidence, err := json.Marshal(agentclaude.HistorySource{ID: id, Cwd: cwd, ConfigDir: config, Path: filepath.Join(config, id+".jsonl")})
			require.NoError(t, err)
			native := &loadCleanupSession{
				id:        id,
				source:    agent.HistorySource{SessionID: id, Scope: agent.HistoryMainSession, Native: evidence},
				eventsErr: errors.New("synthetic Events refusal"),
			}
			closeFailure := errors.New("synthetic native close uncertainty")
			if phase == "relay-claim-close-failure" {
				native.closeErr = &agent.Error{Code: agent.ErrorOutcomeUnknown, Reason: "close_outcome_unknown", Cause: closeFailure}
			}
			provider := &loadCleanupProvider{native: native}
			driver.provider = provider
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err = driver.Start(ctx)
			require.NoError(t, err)
			stream, err := driver.Events()
			require.NoError(t, err)
			read, cancelRead := context.WithCancel(ctx)
			defer cancelRead()
			if phase == "started-marker" {
				provider.onResume = cancelRead
			}
			err = driver.LoadSession(read, id, runtime.Address{Namespace: "one", SessionName: "loaded"}, runtime.SessionSpec{Cwd: cwd}, "load")
			require.Error(t, err)
			require.Equal(t, 1, provider.resumes, "failure must occur after native resume succeeds")
			switch phase {
			case "recovery-save":
				var pathErr *os.PathError
				require.ErrorAs(t, err, &pathErr)
			case "started-marker":
				require.ErrorIs(t, err, context.Canceled)
			default:
				require.Equal(t, 1, native.eventCalls, "failure must reach relay stream acquisition")
			}
			require.Zero(t, driver.opening)
			require.Zero(t, driver.loading)
			h := driver.loads[id]
			require.NotNil(t, h)
			if phase == "relay-claim" {
				require.Nil(t, h.s, "confirmed failed relay cleanup removes its binding")
				require.NoError(t, driver.CancelHistoryLoad(ctx, id, "load"))
				require.Equal(t, 1, native.closeCalls)
				require.NoError(t, driver.Stop(ctx))
				return
			}
			require.NotNil(t, h.s)
			require.Nil(t, h.s.relay, "failure must precede relay establishment")
			require.Same(t, h.s, driver.sessions[id])
			cleanup, cancelCleanup := context.WithTimeout(ctx, 30*time.Millisecond)
			defer cancelCleanup()
			var cleanupErr error
			require.NotPanics(t, func() { cleanupErr = driver.CancelHistoryLoad(cleanup, id, "load") })
			require.Equal(t, 1, native.closeCalls, "native Close remains single attempt")
			require.Same(t, h.s, driver.sessions[id], "failed cleanup must retain ownership")
			if phase == "relay-claim-close-failure" {
				require.ErrorIs(t, cleanupErr, closeFailure)
				require.Error(t, driver.Stop(ctx), "unconfirmed native close must continue to block Stop")
				return
			}
			require.Zero(t, native.eventCalls)
			require.ErrorIs(t, cleanupErr, context.DeadlineExceeded, "the admitted failure marker must still be routed")
			marker, err := stream.Next(ctx)
			require.NoError(t, err)
			replay := marker.Control
			require.NotNil(t, replay)
			require.Equal(t, "load", replay.LoadID)
			require.Contains(t, []string{"failed", "canceled"}, replay.Phase)
			// Advancing Next acknowledges routing of the previous marker.
			ack, cancelAck := context.WithCancel(ctx)
			cancelAck()
			_, err = stream.Next(ack)
			require.ErrorIs(t, err, context.Canceled)
			require.NoError(t, driver.CancelHistoryLoad(ctx, id, "load"))
			require.NotContains(t, driver.sessions, id)
			require.Equal(t, 1, native.closeCalls)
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
	target := &session{
		native: native, source: events.NewSource(),
		address: runtime.Address{Namespace: "one", SessionName: "original"},
	}
	h := &nativeLoad{id: "load", s: target, cancel: cancel, done: make(chan struct{})}
	driver := &Driver{
		life: t.Context(), pipe: events.NewEventPipe(1),
		sessions: map[string]*session{native.ID(): target},
		loads:    map[string]*nativeLoad{native.ID(): h},
	}
	require.NoError(t, driver.startRelay(target, &agentrelay.ReplayConfig{
		Context: load, LoadID: h.id,
		Complete: func(ctx context.Context) error {
			cancel()
			return ctx.Err()
		},
	}))
	select {
	case <-target.relay.Done():
	case <-time.After(time.Second):
		t.Fatal("replay relay did not settle")
	}
	require.ErrorIs(t, target.relay.WaitReplay(), context.Canceled)
	close(h.done)

	for range 2 {
		err := driver.CancelHistoryLoad(t.Context(), native.ID(), h.id)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, runtime.ErrResourcesReleased)
		require.Same(t, target, driver.sessions[native.ID()])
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
	target := &session{
		native: native, source: events.NewSource(),
		address: runtime.Address{Namespace: "one", SessionName: "original"},
	}
	h := &nativeLoad{id: "load", s: target, source: target.source, cancel: cancel, done: make(chan struct{})}
	driver := &Driver{
		life: ctx, pipe: events.NewEventPipe(1), provider: &lifecycleProvider{}, cancel: func() {},
		sessions: map[string]*session{native.ID(): target},
		loads:    map[string]*nativeLoad{native.ID(): h},
	}
	require.NoError(t, driver.startRelay(target, &agentrelay.ReplayConfig{
		Context: load, LoadID: h.id,
		Complete: func(context.Context) error {
			t.Error("canceled replay must not enqueue a completion marker")
			return nil
		},
	}))
	go func() {
		defer close(h.done)
		if err := target.relay.WaitReplay(); !errors.Is(err, context.Canceled) {
			t.Errorf("load result = %v, want context canceled", err)
		}
	}()
	select {
	case <-native.markerTaken:
	case <-ctx.Done():
		t.Fatal("SDK did not reach the completion marker")
	}
	firstWait, abandon := context.WithCancel(ctx)
	defer abandon()
	first := make(chan error, 1)
	go func() { first <- driver.CancelHistoryLoad(firstWait, native.ID(), h.id) }()
	select {
	case <-native.closed:
	case <-ctx.Done():
		t.Fatal("the load did not return cancellation before the SDK tail check")
	}
	abandon()
	require.ErrorIs(t, <-first, context.Canceled)
	require.Same(t, target, driver.sessions[native.ID()])

	close(native.releaseTail)
	for range 2 {
		require.NoError(t, driver.CancelHistoryLoad(ctx, native.ID(), h.id))
	}
	require.ErrorIs(t, target.relay.WaitReplay(), context.Canceled)
	require.NoError(t, target.relay.DeliveryErr())
	require.Equal(t, 1, native.closes)
	require.NotContains(t, driver.sessions, native.ID())
	require.NoError(t, driver.Stop(ctx))
}
