package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type pendingArchiveDriver struct{ *failedResumeDriver }

func (*pendingArchiveDriver) SessionStatus(string, events.Source) agent.SessionStatus {
	return agent.SessionStatus{State: agent.StateRunning}
}

func (d *pendingArchiveDriver) CloseSession(context.Context, string) error {
	if d.closes.Add(1) == 1 {
		return errors.New("injected failed resume cleanup")
	}
	d.released.Store(true)
	return nil
}

func TestArchiveProtectsUnreleasedResumeInput(t *testing.T) {
	const id = "thread-original"
	driver := &pendingArchiveDriver{&failedResumeDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
		exit:               make(chan struct{}),
	}}
	svc, ctx := newProcessService(t, driver, nil)
	defer close(driver.exit)
	session := failedResumeSession(t, svc, id)
	saved, err := svc.meta.CreateSession(session)
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: saved.Status.SessionID}
	result, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("one input")}}})
	require.Nil(t, result.InitialInputReceipt)
	require.ErrorContains(t, err, "outcome_unknown")
	require.EqualValues(t, 1, driver.closes.Load())
	_, err = svc.ArchiveSession(ref)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	require.EqualValues(t, 1, driver.closes.Load())
	stored, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.False(t, stored.Spec.Archived)
	archived, err := svc.ArchiveSessionWithForce(ctx, ref, true)
	require.NoError(t, err)
	require.True(t, archived.Spec.Archived)
	require.EqualValues(t, 2, driver.closes.Load())
	require.EqualValues(t, 1, driver.restores.Load())
}

func TestArchiveDistinguishesFailedAndUnsupportedInteractionQuery(t *testing.T) {
	driver := &chatTestDriver{pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}}
	svc, ctx := newProcessService(t, driver, nil)
	created, err := svc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
		return nil, true, errors.New("injected query failure")
	})
	_, err = svc.ArchiveSession(ref)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	require.Zero(t, driver.closes.Load())
	driver.setQuery(nil)
	archived, err := svc.ArchiveSession(ref)
	require.NoError(t, err)
	require.True(t, archived.Spec.Archived)
	require.EqualValues(t, 1, driver.closes.Load())
}
