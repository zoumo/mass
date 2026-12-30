package service

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type exitFixtureDriver struct {
	closes atomic.Int32
}

func (d *exitFixtureDriver) CloseSession(context.Context, string) error {
	d.closes.Add(1)
	return nil
}

type pendingSession struct {
	runtime.Session
	driver interface {
		CloseSession(context.Context, string) error
	}
	id string
}

func (session pendingSession) Status() agent.SessionStatus {
	if session.Session == nil {
		return agent.SessionStatus{State: events.Unknown}
	}
	return session.Session.Status()
}
func (session pendingSession) Wait(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
func (session pendingSession) Close(ctx context.Context) error {
	return session.driver.CloseSession(ctx, session.id)
}

func pendingBinding(driver interface {
	CloseSession(context.Context, string) error
}, id string,
) *sessionBinding {
	done := make(chan struct{})
	close(done)
	return &sessionBinding{Session: pendingSession{driver: driver, id: id}, readerDone: done}
}

func exitFixture(t *testing.T, d interface {
	CloseSession(context.Context, string) error
},
) (*Service, *runBinding, *lane, runtime.SessionInfo) {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	saved, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec: resource.SessionSpec{
			RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()},
		},
		Status: resource.SessionStatus{
			SessionID: serviceTestSessionID("thread-original"), NativeID: "thread-original", State: events.Running, AppliedGeneration: 1, RuntimeGeneration: 1,
		},
	})
	require.NoError(t, err)
	source := events.NewSource()
	l := &lane{binding: pendingBinding(d, saved.Status.NativeID), source: source, session: saved, queue: newDeliveryQueue(2), done: make(chan struct{})}
	run := &runBinding{started: true, done: make(chan struct{}), lanes: map[string]*lane{saved.Status.SessionID: l}}
	s := NewWithOptions(st.Meta, st.Events, nil, Options{})
	s.runs["agent"] = run
	go s.process(t.Context(), run, l)
	t.Cleanup(func() {
		close(run.done)
		select {
		case <-l.done:
		default:
			l.queue.close()
		}
		<-l.done
		for _, owned := range s.broadcasts {
			require.NoError(t, owned.broadcast.Close())
		}
		require.NoError(t, s.stopContextProjection())
	})
	return s, run, l, runtime.SessionInfo{SessionID: saved.Status.SessionID, Source: source}
}
