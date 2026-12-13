package agentrelay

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
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/zoumo/mass/massd/internal/closetrace"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func heldSession(core *Core, native agent.Session) *Session {
	core.owners++
	session := core.NewSession(runtime.Address{Namespace: "one", SessionName: "test"}).(*Session)
	session.native = native
	session.owned = true
	close(session.ready)
	close(session.opened)
	return session
}

type lifecycleProvider struct {
	agent.Core
	stops int
	err   error
}

func (p *lifecycleProvider) Stop(context.Context) error { p.stops++; return p.err }

func TestStopCachesAdmittedReleaseFailure(t *testing.T) {
	provider := &lifecycleProvider{err: &agent.Error{Code: agent.ErrorUnavailable, Reason: "release_failed"}}
	driver := NewCore(provider, Options{})
	driver.started = true
	first := driver.Stop(t.Context())
	require.Error(t, first)
	require.Same(t, first, driver.Stop(t.Context()))
	require.Equal(t, 1, provider.stops)
	_, err := driver.Start(t.Context())
	require.Error(t, err, "admitted stop is terminal even when release fails")
}

func TestStopRejectsOpenOrResumeInFlightWithoutReleasing(t *testing.T) {
	provider := &lifecycleProvider{}
	driver := NewCore(provider, Options{})
	driver.owners = 1
	require.Error(t, driver.Stop(t.Context()))
	require.Zero(t, provider.stops)
	driver.owners = 0
	require.NoError(t, driver.Stop(t.Context()))
	require.Equal(t, 1, provider.stops)
}

func TestStopRetainsOwnershipWhenSDKRejectsAdmission(t *testing.T) {
	provider := &lifecycleProvider{err: &agent.Error{Code: agent.ErrorFailedPrecondition, Reason: agent.ErrorReasonCoreHasOpenSessions}}
	driver := NewCore(provider, Options{})
	require.Error(t, driver.Stop(t.Context()))
	require.False(t, driver.stopped)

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

func TestConcurrentCloseCachesSDKFailure(t *testing.T) {
	native := &closeResultSession{err: &agent.Error{Code: agent.ErrorUnavailable, Reason: "close_failed"}}
	provider := &lifecycleProvider{}
	driver := NewCore(provider, Options{})
	session := heldSession(driver, native)
	var group sync.WaitGroup
	results := make(chan error, 8)
	for range 8 {
		group.Go(func() { results <- session.Close(t.Context()) })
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
	driver := NewCore(provider, Options{})
	relay, err := Start(t.Context(), Config{Session: native, Address: runtime.Address{Namespace: "one", SessionName: "ended"}, Sink: func(context.Context, events.SessionEvent) error { return nil }})
	require.NoError(t, err)
	<-relay.Done()
	session := heldSession(driver, native)
	session.relay = relay
	require.NoError(t, session.Close(t.Context()), "successful SDK close settles ownership independently of observation health")
	require.NoError(t, session.Close(t.Context()))
	require.Equal(t, 1, native.closes)
	require.NoError(t, driver.Stop(t.Context()))
	require.Equal(t, 1, provider.stops)
	require.NoError(t, session.Close(t.Context()))
}

type eofSession struct{ *closeResultSession }

func (*eofSession) ID() string { return "eof-native" }

type exitedCore struct {
	lifecycleProvider
	exited     bool
	releaseErr error
}

func (p *exitedCore) LocalProcess() (agent.LocalProcess, bool) { return p, true }
func (p *exitedCore) WaitExit(ctx context.Context) (agent.ProcessExit, error) {
	if p.exited {
		return agent.ProcessExit{}, nil
	}
	<-ctx.Done()
	return agent.ProcessExit{}, ctx.Err()
}
func (p *exitedCore) WaitRelease(context.Context) error { return p.releaseErr }

func TestSharedProcessReleaseSettlesPreviouslyFailedClose(t *testing.T) {
	core := &exitedCore{releaseErr: errors.New("release unconfirmed")}
	driver := NewCore(core, Options{})
	native := &eofSession{&closeResultSession{err: errors.New("native close failed")}}
	session := heldSession(driver, native)
	require.Error(t, session.Close(t.Context()))
	require.Equal(t, 1, native.closes)
	core.exited = true
	require.ErrorIs(t, session.Close(t.Context()), core.releaseErr)
	require.Error(t, driver.Stop(t.Context()))
	core.releaseErr = nil
	require.NoError(t, session.Close(t.Context()))
	require.NoError(t, driver.Stop(t.Context()))
	require.Equal(t, 1, native.closes)
	require.Equal(t, 1, core.stops)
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

func TestSessionCloseStageTelemetry(t *testing.T) {
	const secret = "private-native-diagnostic"
	for _, tc := range []struct {
		name        string
		stage       string
		outcome     string
		relayResult string
	}{
		{"native_release", "native_release", "failed", ""},
		{"session_relay", "session_relay", "context_deadline_exceeded", "unknown"},
		{"session_route_ack", "session_route_ack", "context_deadline_exceeded", "no_error_reported"},
		{"relay_error", "session_relay", "failed", "error_reported"},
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
			target := heldSession(NewCore(&lifecycleProvider{}, Options{}), native)
			target.pipe = pipe
			if tc.name == "native_release" {
				native.err = &agent.Error{Code: "unavailable", Reason: secret, Message: secret}
			} else {
				if tc.name == "relay_error" {
					native.streamErr = errors.New(secret)
				}
				var err error
				target.relay, err = Start(t.Context(), Config{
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
				if tc.name == "session_route_ack" || tc.name == "relay_error" {
					close(native.release)
					<-target.relay.Done()
				}
				if tc.name == "session_route_ack" {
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
			err := target.Close(ctx)
			span.End()

			switch tc.name {
			case "native_release":
				require.ErrorContains(t, err, secret)
			case "relay_error":
				require.NoError(t, err, "a relay error does not undo native release or a completed flush")
			default:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
			require.NotErrorIs(t, err, runtime.ErrResourcesReleased, "telemetry must not change the Session result")
			require.Equal(t, 1, native.closes)
			require.Equal(t, tc.name != "relay_error", target.owned)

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
					attribute.String("stage", "session_relay"), attribute.String("relay_result", tc.relayResult),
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
			case "session_relay":
				close(native.release)
				<-target.relay.Done()
			case "session_route_ack":
				ack, stop := context.WithCancel(t.Context())
				stop()
				_, err = pipe.Next(ack)
				require.ErrorIs(t, err, context.Canceled)
			}
			if tc.name != "native_release" {
				require.NoError(t, target.Close(t.Context()))
				require.Equal(t, 1, native.closes, "a later close reuses native release evidence")
			}
		})
	}
}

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

func (*exitedResumeSession) Capabilities() agent.Capabilities     { return agent.Capabilities{} }
func (*exitedResumeSession) EffectiveTools() agent.EffectiveTools { return agent.EffectiveTools{} }
func TestExitedSessionRequiresReleaseProof(t *testing.T) {
	native := &exitedResumeSession{process: exitedProcess{released: make(chan struct{})}}
	core := NewCore(&lifecycleProvider{}, Options{})
	session := heldSession(core, native)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, session.Close(ctx), context.Canceled)
	require.Error(t, core.Stop(t.Context()))
	close(native.process.released)
	require.NoError(t, session.Close(t.Context()))
	require.NoError(t, core.Stop(t.Context()))
	require.Zero(t, native.closes)
}

func TestExitedReplaySeparatesReadFailureFromReleaseProof(t *testing.T) {
	native := &exitedResumeSession{process: exitedProcess{released: make(chan struct{})}}
	close(native.process.released)
	core := NewCore(&lifecycleProvider{}, Options{})
	session := heldSession(core, native)
	relay, err := Start(t.Context(), Config{Session: native, Address: session.address, Sink: session.pipe.Send, Replay: &ReplayConfig{Context: t.Context(), LoadID: "load", Complete: func(context.Context) error { t.Error("replay without marker"); return nil }}})
	require.NoError(t, err)
	session.relay = relay
	require.Error(t, relay.WaitReplay())
	require.NoError(t, relay.DeliveryErr())
	require.NoError(t, session.Close(t.Context()))
	require.NoError(t, core.Stop(t.Context()))
	require.Zero(t, native.closes)
}

func TestResumeMismatchRequiresCleanupBeforeFirstInput(t *testing.T) {
	native := &exitedResumeSession{process: exitedProcess{released: make(chan struct{})}}
	core := NewCore(failedResumeProvider{native: native}, Options{Validate: runtime.ValidateTextInput, Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil }})
	core.started = true
	session := core.NewSession(runtime.Address{Namespace: "one", SessionName: "original"})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	info, err := session.Open(ctx, runtime.OpenRequest{ResumeID: "different", Spec: runtime.SessionSpec{Cwd: t.TempDir()}, InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("do not send")}}})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "resume_identity_mismatch")
	require.NotErrorIs(t, err, runtime.ErrResourcesReleased)
	require.Empty(t, info.SessionID)
	close(native.process.released)
	require.NoError(t, session.Close(t.Context()))
	require.Zero(t, native.closes)
	require.Zero(t, core.owners)
}

type failedInputSession struct {
	exitedResumeSession
	returned chan struct{}
}

func (session *failedInputSession) Events() (agent.EventStream, error) { return session, nil }
func (session *failedInputSession) Next(context.Context) (agent.Event, error) {
	<-session.returned
	return agent.Event{}, io.EOF
}

func (session *failedInputSession) StartOrSteer(ctx context.Context, input agent.Input) (agent.InputReceipt, error) {
	close(session.returned)
	return session.exitedResumeSession.StartOrSteer(ctx, input)
}

func TestResumeFailedFirstInputRetainsSessionUntilRelease(t *testing.T) {
	native := &failedInputSession{returned: make(chan struct{})}
	native.process.released = make(chan struct{})
	core := NewCore(failedResumeProvider{native: native}, Options{Validate: runtime.ValidateTextInput, Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil }})
	core.started = true
	session := core.NewSession(runtime.Address{Namespace: "one", SessionName: "original"})
	info, err := session.Open(t.Context(), runtime.OpenRequest{ResumeID: native.ID(), Spec: runtime.SessionSpec{Cwd: t.TempDir()}, InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("once")}}})
	require.ErrorContains(t, err, "resume_input_unverified")
	require.NotErrorIs(t, err, runtime.ErrResourcesReleased)
	require.Equal(t, native.ID(), info.SessionID)
	require.True(t, info.Source.SameRun(info.Source))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, session.Close(ctx), context.Canceled)
	require.Error(t, core.Stop(t.Context()))
	close(native.process.released)
	require.NoError(t, session.Close(t.Context()))
	require.Zero(t, core.owners)
}

func (*closeResultSession) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }
