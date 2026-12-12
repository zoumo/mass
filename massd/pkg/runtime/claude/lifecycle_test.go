package claude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/zoumo/mass/massd/internal/closetrace"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/pkg/runtime/internal/recovery"
)

type lifecycleProvider struct {
	agent.Core
	stops int
	err   error
}

func (p *lifecycleProvider) Stop(context.Context) error { p.stops++; return p.err }

func TestStopCachesAdmittedReleaseFailure(t *testing.T) {
	provider := &lifecycleProvider{err: &agent.Error{Code: agent.ErrorUnavailable, Reason: "release_failed"}}
	driver := &Driver{provider: provider, pipe: events.NewEventPipe(128), sessions: map[string]*session{}, cancel: func() {}}
	first := driver.Stop(t.Context())
	require.Error(t, first)
	require.Same(t, first, driver.Stop(t.Context()))
	require.Equal(t, 1, provider.stops)
	_, err := driver.Start(t.Context())
	require.Error(t, err, "admitted stop is terminal even when release fails")
}

func TestStopRejectsOpenOrResumeInFlightWithoutReleasing(t *testing.T) {
	provider := &lifecycleProvider{}
	driver := &Driver{provider: provider, pipe: events.NewEventPipe(128), sessions: map[string]*session{}, cancel: func() {}}
	driver.opening = 1
	require.Error(t, driver.Stop(t.Context()))
	require.Zero(t, provider.stops)
	driver.opening = 0
	require.NoError(t, driver.Stop(t.Context()))
	require.Equal(t, 1, provider.stops)
}

func TestStopRetainsOwnershipWhenSDKRejectsAdmission(t *testing.T) {
	provider := &lifecycleProvider{err: &agent.Error{Code: agent.ErrorFailedPrecondition, Reason: "provider_has_open_sessions"}}
	driver := &Driver{provider: provider, pipe: events.NewEventPipe(128), sessions: map[string]*session{}, cancel: func() {}}
	require.Error(t, driver.Stop(t.Context()))
	require.False(t, driver.stopped)
	require.False(t, driver.stopping)
	provider.err = nil
	require.NoError(t, driver.Stop(t.Context()))
	require.Equal(t, 2, provider.stops)
}

type closeResultSession struct {
	agent.Session
	closes int
	err    error
}

func (s *closeResultSession) Close(context.Context) error { s.closes++; return s.err }

type exitedProcess struct{ released chan struct{} }

func (p exitedProcess) WaitExit(context.Context) (agent.ProcessExit, error) {
	return agent.ProcessExit{}, nil
}

func (p exitedProcess) WaitRelease(ctx context.Context) error {
	select {
	case <-p.released:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestReleaseExitedSessionWaitsForProofWithoutNativeClose(t *testing.T) {
	process := exitedProcess{released: make(chan struct{})}
	native := &closeResultSession{}
	source := events.NewSource()
	driver := &Driver{pipe: events.NewEventPipe(1), sessions: map[string]*session{
		"native": {native: native, source: source, process: process},
	}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, runtime.CloseBoundSession(ctx, driver, "native", source))
	require.Contains(t, driver.sessions, "native")
	close(process.released)
	require.NoError(t, runtime.CloseBoundSession(t.Context(), driver, "native", source))
	require.NotContains(t, driver.sessions, "native")
	require.Zero(t, native.closes)
}

type failedResumeProvider struct {
	agent.Core
	native agent.Session
}

func (p failedResumeProvider) Resume(context.Context, agent.ResumeOptions) (agent.Session, error) {
	return p.native, nil
}

type exitedResumeSession struct {
	closeResultSession
	process exitedProcess
}

func (*exitedResumeSession) ID() string { return "native" }

func (s *exitedResumeSession) LocalProcess() (agent.LocalProcess, bool) { return s.process, true }

func (*exitedResumeSession) StartOrSteer(context.Context, agent.Input) (agent.InputReceipt, error) {
	return agent.InputReceipt{}, &agent.Error{Code: agent.ErrorOutcomeUnknown, Reason: "input_failed"}
}

func TestClaudeFailedInputResumeRetainsExitedNativeSource(t *testing.T) {
	native := &exitedResumeSession{process: exitedProcess{released: make(chan struct{})}}
	close(native.process.released)
	address := runtime.Address{Namespace: "one", SessionName: "original"}
	spec := runtime.SessionSpec{Cwd: t.TempDir()}
	vault := recovery.Vault{Dir: t.TempDir(), Kind: "claude", Owner: "agent", Executable: "peer"}
	require.NoError(t, vault.Save(native.ID(), address, spec, map[string]string{"id": native.ID(), "cwd": spec.Cwd}))
	driver := &Driver{
		provider: failedResumeProvider{native: native}, life: t.Context(), pipe: events.NewEventPipe(1),
		sessions: map[string]*session{}, vault: vault, started: true,
	}
	resumed, err := driver.ResumeSessionWithInput(t.Context(), native.ID(), address, spec, runtime.Input{Content: []events.ContentBlock{events.Text("new input")}})
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "outcome_unknown", public.Code)
	require.Equal(t, native.ID(), resumed.SessionID)
	require.Nil(t, resumed.InitialInputReceipt)
	exited, err := driver.WaitSessionExit(t.Context(), resumed.SessionID, resumed.Source)
	require.NoError(t, err)
	require.True(t, exited)
	require.NoError(t, runtime.CloseBoundSession(t.Context(), driver, resumed.SessionID, resumed.Source))
	require.Zero(t, native.closes)
	require.NotContains(t, driver.sessions, resumed.SessionID)
}

func TestClaudeExitedReplaySeparatesReadFailureFromReleaseProof(t *testing.T) {
	native := &closeResultSession{}
	source := events.NewSource()
	release := make(chan struct{})
	close(release)
	driver := &Driver{life: t.Context(), pipe: events.NewEventPipe(1), sessions: map[string]*session{
		"native": {
			native: native, source: source, process: exitedProcess{released: release},
			address: runtime.Address{Namespace: "one", SessionName: "original"},
		},
	}}
	target := driver.sessions["native"]
	require.NoError(t, driver.startRelay(target, &agentrelay.ReplayConfig{
		Context: t.Context(), LoadID: "load", Complete: func(context.Context) error {
			t.Error("the interrupted replay must never report completion")
			return nil
		},
	}))
	require.Error(t, target.relay.WaitReplay())
	require.NoError(t, target.relay.DeliveryErr())
	require.NoError(t, runtime.CloseBoundSession(t.Context(), driver, "native", source))
	require.Zero(t, native.closes)
	require.NotContains(t, driver.sessions, "native")
}

func TestConcurrentCloseCachesSDKFailure(t *testing.T) {
	native := &closeResultSession{err: &agent.Error{Code: agent.ErrorUnavailable, Reason: "close_failed"}}
	provider := &lifecycleProvider{}
	driver := &Driver{provider: provider, pipe: events.NewEventPipe(128), sessions: map[string]*session{}, cancel: func() {}}
	driver.sessions["native"] = &session{native: native}
	var group sync.WaitGroup
	results := make(chan error, 8)
	for range 8 {
		group.Go(func() { results <- driver.CloseSession(t.Context(), "native") })
	}
	group.Wait()
	close(results)
	var first error
	for err := range results {
		require.Error(t, err)
		if first == nil {
			first = err
		}
		require.Same(t, first, err)
	}
	require.Equal(t, 1, native.closes)
	require.Error(t, driver.Stop(t.Context()), "failed close retains the original binding")
	require.Zero(t, provider.stops)
}

func (s *closeResultSession) Events() (agent.EventStream, error)        { return s, nil }
func (s *closeResultSession) Next(context.Context) (agent.Event, error) { return agent.Event{}, io.EOF }

func (s *closeResultSession) Wait(context.Context) error {
	return errors.New("old observation failure")
}

func TestCloseAfterNaturalEOFSettlesDrainedOwnership(t *testing.T) {
	native := &closeResultSession{}
	provider := &lifecycleProvider{}
	driver := &Driver{provider: provider, pipe: events.NewEventPipe(128), sessions: map[string]*session{}, cancel: func() {}}
	relay, err := agentrelay.Start(t.Context(), agentrelay.Config{Session: native, Address: runtime.Address{Namespace: "one", SessionName: "ended"}, Sink: func(context.Context, events.SessionEvent) error { return nil }})
	require.NoError(t, err)
	<-relay.Done()
	driver.sessions["native"] = &session{native: native, relay: relay}
	require.NoError(t, driver.CloseSession(t.Context(), "native"), "successful SDK close settles ownership independently of observation health")
	require.NoError(t, driver.CloseSession(t.Context(), "native"))
	require.Equal(t, 1, native.closes)
	require.NoError(t, driver.Stop(t.Context()))
	require.Equal(t, 1, provider.stops)
	require.NoError(t, driver.CloseSession(t.Context(), "native"))
}

func TestTerminalCloseRequiresEventDrainBeforeStop(t *testing.T) {
	terminal := &nativeclaude.Error{Op: "session", Err: nativeclaude.ErrUnexpectedEOF}
	native := &closeResultSession{err: &agent.Error{Reason: "close_failed", Cause: terminal}}
	provider := &lifecycleProvider{}
	pipe := events.NewEventPipe(1)
	driver := &Driver{provider: provider, pipe: pipe, sessions: map[string]*session{"native": {native: native}}, cancel: func() {}}
	control := events.LoadControl{
		Namespace: "one", SessionName: "ended", SessionID: "native", Source: events.NewSource(),
		LoadID: "load", Phase: "failed",
	}
	require.NoError(t, pipe.SendLoadControl(t.Context(), control))
	_, err := pipe.Next(t.Context())
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	pending := driver.CloseSession(canceled, "native")
	require.ErrorIs(t, pending, terminal)
	require.NotErrorIs(t, pending, runtime.ErrResourcesReleased)
	require.Error(t, driver.Stop(t.Context()), "the consumer has not acknowledged the event")
	require.Zero(t, provider.stops)

	_, err = pipe.Next(canceled) // A new read acknowledges the previous delivery.
	require.ErrorIs(t, err, context.Canceled)
	closeErr := driver.CloseSession(t.Context(), "native")
	require.ErrorIs(t, closeErr, runtime.ErrResourcesReleased)
	require.ErrorIs(t, closeErr, terminal)
	require.Same(t, closeErr, driver.CloseSession(t.Context(), "native"))
	require.Equal(t, 1, native.closes)
	require.NoError(t, driver.Stop(t.Context()))
}

type closeStageReceiver struct {
	closeResultSession
	receiving chan struct{}
	release   chan struct{}
	streamErr error
}

func (s *closeStageReceiver) Events() (agent.EventStream, error) { return s, nil }

func (s *closeStageReceiver) Next(ctx context.Context) (agent.Event, error) {
	close(s.receiving)
	select {
	case <-s.release:
		if s.streamErr != nil {
			return agent.Event{}, s.streamErr
		}
		return agent.Event{}, io.EOF
	case <-ctx.Done():
		return agent.Event{}, ctx.Err()
	}
}

func TestClaudeCloseStageTelemetry(t *testing.T) {
	const secret = "private-native-diagnostic"
	for _, tc := range []struct {
		name        string
		stage       string
		outcome     string
		relayResult string
	}{
		{"native_release", "native_release", "failed", ""},
		{"claude_relay", "claude_relay", "context_deadline_exceeded", "unknown"},
		{"driver_route_ack", "driver_route_ack", "context_deadline_exceeded", "no_error_reported"},
		{"relay_error", "claude_relay", "failed", "error_reported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(previous) })
			recorder := tracetest.NewSpanRecorder()
			traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.Background())) })

			pipe := events.NewEventPipe(1)
			native := &closeStageReceiver{receiving: make(chan struct{}), release: make(chan struct{})}
			driver := &Driver{pipe: pipe, sessions: map[string]*session{"native": {native: native}}}
			target := driver.sessions["native"]
			target.source = events.NewSource()
			if tc.name == "native_release" {
				native.err = &runtime.OperationError{Code: "unavailable", Reason: secret, Message: secret}
			} else {
				if tc.name == "relay_error" {
					native.streamErr = errors.New(secret)
				}
				var err error
				target.relay, err = agentrelay.Start(t.Context(), agentrelay.Config{
					Session: native, Address: runtime.Address{Namespace: "one", SessionName: "target"},
					Sink: func(context.Context, events.SessionEvent) error { return nil },
				})
				require.NoError(t, err)
				t.Cleanup(func() {
					target.relay.Close()
					<-target.relay.Done()
				})
				select {
				case <-native.receiving:
				case <-time.After(time.Second):
					t.Fatal("Claude relay did not reach its offline receive gate")
				}
				if tc.name == "driver_route_ack" || tc.name == "relay_error" {
					close(native.release)
					<-target.relay.Done()
				}
				if tc.name == "driver_route_ack" {
					require.NoError(t, pipe.SendLoadControl(t.Context(), events.LoadControl{
						Namespace: "one", SessionName: "target", SessionID: "native", Source: target.source,
						LoadID: secret, Phase: "failed",
					}))
					_, err = pipe.Next(t.Context())
					require.NoError(t, err, "hold the last fact without acknowledging its routing")
				}
			}

			budget, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			ctx, span := traces.Tracer("test").Start(budget, "mass.session.close")
			ctx = closetrace.Bind(ctx, "native", "claude")
			delivery, err := driver.CloseSessionWithDelivery(ctx, "native")
			span.End()
			require.Zero(t, delivery)
			switch tc.name {
			case "native_release":
				require.ErrorIs(t, err, native.err)
			case "relay_error":
				require.NoError(t, err, "a relay error does not undo native release or a completed flush")
			default:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
			require.NotErrorIs(t, err, runtime.ErrResourcesReleased, "telemetry must not change the Driver result")
			require.Equal(t, 1, native.closes)
			require.Equal(t, tc.name != "relay_error", driver.sessions["native"] != nil)

			recorded := recorder.Ended()
			require.Len(t, recorded, 1)
			released := attribute.Bool("native_released", tc.name != "native_release")
			require.Subset(t, recorded[0].Attributes(), []attribute.KeyValue{
				released, attribute.String("session_id", "native"), attribute.String("provider", "claude"),
			})
			stages := recorded[0].Events()
			require.NotEmpty(t, stages)
			require.Subset(t, stages[0].Attributes, []attribute.KeyValue{attribute.String("stage", "native_release"), released})
			if tc.relayResult != "" {
				require.Contains(t, stages[0].Attributes, attribute.String("outcome", "success"))
				require.Subset(t, stages[1].Attributes, []attribute.KeyValue{
					attribute.String("stage", "claude_relay"), attribute.String("relay_result", tc.relayResult),
				})
			}
			result := stages[len(stages)-1]
			if tc.name == "relay_error" {
				require.Contains(t, result.Attributes, attribute.String("outcome", "success"))
				result = stages[1]
			}
			require.Equal(t, "close.stage", result.Name)
			require.Subset(t, result.Attributes, []attribute.KeyValue{attribute.String("stage", tc.stage), attribute.String("outcome", tc.outcome)})
			require.NotContains(t, fmt.Sprint(recorded[0].Attributes(), recorded[0].Events(), recorded[0].Status()), secret)
			require.Contains(t, logs.String(), `"stage":"`+tc.stage+`","outcome":"`+tc.outcome+`"`)
			require.Contains(t, logs.String(), `"trace_id":"`+span.SpanContext().TraceID().String()+`"`)
			require.NotContains(t, logs.String(), secret)

			switch tc.name {
			case "claude_relay":
				close(native.release)
				<-target.relay.Done()
			case "driver_route_ack":
				ack, stop := context.WithCancel(t.Context())
				stop()
				_, err = pipe.Next(ack)
				require.ErrorIs(t, err, context.Canceled)
			}
			if tc.name != "native_release" {
				delivery, err := driver.CloseSessionWithDelivery(t.Context(), "native")
				require.NoError(t, err)
				if tc.name == "relay_error" {
					require.Zero(t, delivery)
				} else {
					require.Equal(t, target.source, delivery)
				}
				require.Equal(t, 1, native.closes, "a later close reuses native release evidence")
			}
		})
	}
}
