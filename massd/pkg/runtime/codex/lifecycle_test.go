package codex

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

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
	driver := newDriver(recovery.Vault{}, options{}, provider, nil)
	driver.providerReady = true
	first := driver.Stop(t.Context())
	require.Error(t, first)
	require.Same(t, first, driver.Stop(t.Context()))
	require.Equal(t, 1, provider.stops)
	_, err := driver.Start(t.Context())
	require.Error(t, err, "admitted stop is terminal even when release fails")
}

func TestStopRejectsOpenOrResumeInFlightWithoutReleasing(t *testing.T) {
	provider := &lifecycleProvider{}
	driver := newDriver(recovery.Vault{}, options{}, provider, nil)
	driver.opening = 1
	require.Error(t, driver.Stop(t.Context()))
	require.Zero(t, provider.stops)
	driver.opening = 0
	require.NoError(t, driver.Stop(t.Context()))
	require.Equal(t, 1, provider.stops)
}

func TestStopRetainsOwnershipWhenSDKRejectsAdmission(t *testing.T) {
	provider := &lifecycleProvider{err: &agent.Error{Code: agent.ErrorFailedPrecondition, Reason: "provider_has_open_sessions"}}
	driver := newDriver(recovery.Vault{}, options{}, provider, nil)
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

func TestConcurrentCloseCachesSDKFailure(t *testing.T) {
	native := &closeResultSession{err: &agent.Error{Code: agent.ErrorUnavailable, Reason: "close_failed"}}
	provider := &lifecycleProvider{}
	driver := newDriver(recovery.Vault{}, options{}, provider, nil)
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
	driver := newDriver(recovery.Vault{}, options{}, provider, nil)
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

type eofSession struct{ *closeResultSession }

func (*eofSession) ID() string { return "eof-native" }

func TestBoundSessionReportsUnexpectedEOF(t *testing.T) {
	driver := newDriver(recovery.Vault{}, options{}, &lifecycleProvider{}, nil)
	driver.life = t.Context()
	s, err := driver.bindSession(&eofSession{&closeResultSession{}}, runtime.Address{Namespace: "one", SessionName: "eof"}, events.NewSource(), nil)
	require.NoError(t, err)
	<-s.relay.Done()
	var operation *runtime.OperationError
	require.ErrorAs(t, s.observationError(), &operation)
	require.Equal(t, "outcome_unknown", operation.Code)
	require.Equal(t, "session_observation_eof", operation.Reason)
	delivery, err := driver.CloseSessionWithDelivery(t.Context(), s.native.ID())
	require.NoError(t, err)
	require.Zero(t, delivery)
}

type eofOnCloseSession struct {
	eofSession
	closed chan struct{}
}

func (s *eofOnCloseSession) Events() (agent.EventStream, error) { return s, nil }

func (s *eofOnCloseSession) Close(context.Context) error {
	close(s.closed)
	return nil
}

func (s *eofOnCloseSession) Next(ctx context.Context) (agent.Event, error) {
	select {
	case <-s.closed:
		return agent.Event{}, io.EOF
	case <-ctx.Done():
		return agent.Event{}, ctx.Err()
	}
}

func TestCloseReportsOnlyTheBoundDeliverySource(t *testing.T) {
	driver := newDriver(recovery.Vault{}, options{}, &lifecycleProvider{}, nil)
	driver.life = t.Context()
	native := &eofOnCloseSession{eofSession{&closeResultSession{}}, make(chan struct{})}
	source := events.NewSource()
	_, err := driver.bindSession(native, runtime.Address{Namespace: "one", SessionName: "ended"}, source, nil)
	require.NoError(t, err)
	delivery, err := driver.CloseSessionWithDelivery(t.Context(), native.ID())
	require.NoError(t, err)
	require.Equal(t, source, delivery)
	delivery, err = driver.CloseSessionWithDelivery(t.Context(), native.ID())
	require.NoError(t, err)
	require.Zero(t, delivery)
}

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
	driver := newDriver(recovery.Vault{}, options{}, core, nil)
	driver.life = t.Context()
	native := &eofSession{&closeResultSession{err: errors.New("native close failed")}}
	session, err := driver.bindSession(native, runtime.Address{Namespace: "one", SessionName: "test"}, events.NewSource(), nil)
	require.NoError(t, err)
	<-session.relay.Done()
	require.Error(t, driver.CloseSession(t.Context(), native.ID()))
	require.Equal(t, 1, native.closes)
	core.exited = true
	require.ErrorIs(t, driver.CloseSession(t.Context(), native.ID()), core.releaseErr)
	require.Error(t, driver.Stop(t.Context()))
	core.releaseErr = nil
	require.NoError(t, driver.CloseSession(t.Context(), native.ID()))
	require.NoError(t, driver.Stop(t.Context()))
	require.Equal(t, 1, native.closes)
	require.Equal(t, 1, core.stops)
}
