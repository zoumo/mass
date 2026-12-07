package service_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
)

type annotationFactory struct{ driver runtime.Driver }

func (annotationFactory) Validate(runtime.Config) error { return nil }
func (factory annotationFactory) New(string, runtime.Config) (runtime.Driver, error) {
	return factory.driver, nil
}

type titleWrite struct{ sessionID, title string }

type titleDriver struct {
	*defaultsDriver
	meta      metastore.MetaStore
	writes    []titleWrite
	native    map[string]string
	nativeErr error
	onWrite   func(context.Context)
	closes    atomic.Int32
}

func (driver *titleDriver) SetSessionTitle(ctx context.Context, sessionID, title string) error {
	saved, err := driver.meta.GetSession(resource.SessionRef{SessionID: sessionID})
	if err != nil || saved.Metadata.Annotations[resource.SessionTitleAnnotation] != title {
		return errors.New("native title dispatched before annotation commit")
	}
	driver.writes = append(driver.writes, titleWrite{sessionID, title})
	if driver.onWrite != nil {
		driver.onWrite(ctx)
	}
	if driver.nativeErr == nil {
		driver.native[sessionID] = title
	}
	return driver.nativeErr
}

func (driver *titleDriver) CloseSession(ctx context.Context, id string) error {
	driver.closes.Add(1)
	return driver.defaultsDriver.CloseSession(ctx, id)
}

type annotationConflictStore struct {
	metastore.MetaStore
	conflict bool
	updates  int
}

func (meta *annotationConflictStore) UpdateSession(session resource.Session) (resource.Session, error) {
	meta.updates++
	if meta.conflict {
		meta.conflict = false
		concurrent, err := meta.MetaStore.GetSession(resource.SessionRef{SessionID: session.Status.SessionID})
		if err != nil {
			return resource.Session{}, err
		}
		concurrent.Metadata.Annotations["concurrent"] = "preserve"
		if _, err := meta.MetaStore.UpdateSession(concurrent); err != nil {
			return resource.Session{}, err
		}
	}
	return meta.MetaStore.UpdateSession(session)
}

func newAnnotationsFixture(t *testing.T, supportsTitle bool) (*service.Service, *titleDriver, *annotationConflictStore) {
	t.Helper()
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	meta := &annotationConflictStore{MetaStore: stores.Meta}
	driver := &titleDriver{
		defaultsDriver: &defaultsDriver{pipe: events.NewEventPipe(32)},
		meta:           meta,
		native:         map[string]string{},
	}
	var implementation runtime.Driver = driver.defaultsDriver
	if supportsTitle {
		implementation = driver
	}
	svc := service.NewWithOptions(meta, stores.Events, runtime.NewRegistry(map[string]runtime.Factory{
		"fixture": annotationFactory{driver: implementation},
	}), service.Options{})
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(cleanup))
		require.NoError(t, stores.Close())
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	return svc, driver, meta
}

func annotatedSession(name string, annotations map[string]string) resource.Session {
	return resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: name, Annotations: annotations},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	}
}

func TestSessionAnnotationsSetChangeAndDeleteTitle(t *testing.T) {
	svc, driver, meta := newAnnotationsFixture(t, true)
	ctx := t.Context()
	titleKey := resource.SessionTitleAnnotation
	original, err := svc.CreateSession(ctx, annotatedSession("one", map[string]string{titleKey: "初始 标题", "keep": "original"}))
	require.NoError(t, err)
	sessionID := original.Status.SessionID
	ref := resource.SessionRef{SessionID: sessionID}
	require.Equal(t, []titleWrite{{sessionID, "初始 标题"}}, driver.writes)

	_, err = svc.CreateSession(ctx, annotatedSession("untitled", nil))
	require.NoError(t, err)
	require.Len(t, driver.writes, 1)
	untitledRef := resource.SessionRef{Namespace: "demo", Name: "untitled"}
	titled, err := svc.PatchAnnotations(ctx, untitledRef, map[string]*string{titleKey: new("首次 设置")})
	require.NoError(t, err)
	require.Equal(t, titleWrite{titled.Status.SessionID, "首次 设置"}, driver.writes[1])

	meta.conflict = true
	updated, err := svc.PatchAnnotations(ctx, ref, map[string]*string{titleKey: new(" 新 标题 ")})
	require.NoError(t, err)
	require.Equal(t, map[string]string{titleKey: " 新 标题 ", "keep": "original", "concurrent": "preserve"}, updated.Metadata.Annotations)
	require.Equal(t, original.Spec, updated.Spec)
	require.Equal(t, original.Status, updated.Status)
	require.Equal(t, original.Metadata.Generation, updated.Metadata.Generation)
	require.Equal(t, original.Metadata.Name, updated.Metadata.Name)
	require.Equal(t, original.Metadata.UID, updated.Metadata.UID)
	require.NotEqual(t, original.Metadata.ResourceVersion, updated.Metadata.ResourceVersion)
	require.Equal(t, 3, meta.updates, "initial title patch and two CAS attempts")
	require.Equal(t, titleWrite{sessionID, " 新 标题 "}, driver.writes[2])

	same, err := svc.PatchAnnotations(ctx, ref, map[string]*string{titleKey: new(" 新 标题 ")})
	require.NoError(t, err)
	require.Equal(t, updated.Metadata.ResourceVersion, same.Metadata.ResourceVersion)
	_, err = svc.PatchAnnotations(ctx, ref, map[string]*string{"keep": new("changed")})
	require.NoError(t, err)
	deleted, err := svc.PatchAnnotations(ctx, ref, map[string]*string{titleKey: nil})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"keep": "changed", "concurrent": "preserve"}, deleted.Metadata.Annotations)
	require.Len(t, driver.writes, 3)
	require.Equal(t, " 新 标题 ", driver.native[sessionID])

	_, err = svc.CloseSession(ctx, untitledRef)
	require.NoError(t, err)
	deletedOffline, err := svc.PatchAnnotations(ctx, untitledRef, map[string]*string{titleKey: nil})
	require.NoError(t, err)
	require.Empty(t, deletedOffline.Metadata.Annotations)
	require.Equal(t, "首次 设置", driver.native[titled.Status.SessionID])
	repeated, err := svc.PatchAnnotations(ctx, untitledRef, map[string]*string{titleKey: nil})
	require.NoError(t, err)
	require.Equal(t, deletedOffline.Metadata.ResourceVersion, repeated.Metadata.ResourceVersion)
	require.Len(t, driver.writes, 3)
	offlineTitle, err := svc.PatchAnnotations(ctx, untitledRef, map[string]*string{titleKey: new("仅保存")})
	require.NoError(t, err)
	require.Equal(t, "仅保存", offlineTitle.Metadata.Annotations[titleKey])
	require.Equal(t, "offline", string(offlineTitle.Status.State))
	require.Len(t, driver.writes, 3)
	require.Len(t, driver.opens, 2)
	require.Empty(t, driver.resumes)
}

func TestCreateSessionTitleWaitCancellationDoesNotCompensate(t *testing.T) {
	svc, driver, _ := newAnnotationsFixture(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	driver.onWrite = func(owner context.Context) {
		cancel()
		select {
		case <-release:
		case <-owner.Done():
		}
	}
	titleKey := resource.SessionTitleAnnotation
	created, err := svc.CreateSession(ctx, annotatedSession("one", map[string]string{titleKey: "initial"}))
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, "initial", created.Metadata.Annotations[titleKey])
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	close(release)
	released = true

	updated, err := svc.PatchAnnotations(t.Context(), ref, map[string]*string{titleKey: new("next")})
	require.NoError(t, err)
	require.Equal(t, "next", updated.Metadata.Annotations[titleKey])
	require.Equal(t, []titleWrite{{ref.SessionID, "initial"}, {ref.SessionID, "next"}}, driver.writes)
	require.Zero(t, driver.closes.Load())
}

func TestSessionTitleFailureKeepsCommittedAnnotations(t *testing.T) {
	for _, code := range []string{"no_setter", "unsupported", "native_rejected", "outcome_unknown", "deadline_exceeded"} {
		t.Run(code, func(t *testing.T) {
			svc, driver, _ := newAnnotationsFixture(t, code != "no_setter")
			ctx := t.Context()
			titleKey := resource.SessionTitleAnnotation
			nativeErr := &runtime.OperationError{Code: code, Reason: "fixture_title_error"}
			driver.nativeErr = nativeErr
			created, err := svc.CreateSession(ctx, annotatedSession("one", map[string]string{titleKey: "first"}))
			require.NoError(t, err)
			require.Equal(t, "first", created.Metadata.Annotations[titleKey])
			ref := resource.SessionRef{SessionID: created.Status.SessionID}
			updated, err := svc.PatchAnnotations(ctx, ref, map[string]*string{titleKey: new("second")})
			if code == "no_setter" || code == "unsupported" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, nativeErr)
			}
			saved, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, saved.Metadata.ResourceVersion, updated.Metadata.ResourceVersion)
			require.Equal(t, "second", saved.Metadata.Annotations[titleKey])
			_, err = svc.PatchAnnotations(ctx, ref, map[string]*string{titleKey: new("second")})
			require.NoError(t, err)
			if code == "no_setter" {
				require.Empty(t, driver.writes)
			} else {
				require.Equal(t, []titleWrite{{ref.SessionID, "first"}, {ref.SessionID, "second"}}, driver.writes)
			}
			require.Zero(t, driver.closes.Load())
			require.Len(t, driver.opens, 1)
			require.Empty(t, driver.resumes)
		})
	}
}

func TestInvalidSessionTitleDoesNotWriteAnnotationsOrDispatch(t *testing.T) {
	svc, driver, meta := newAnnotationsFixture(t, true)
	ctx := t.Context()
	titleKey := resource.SessionTitleAnnotation
	for _, invalid := range []string{"", " \u3000 ", "nul\x00title", "\xff"} {
		_, err := svc.CreateSession(ctx, annotatedSession("invalid", map[string]string{titleKey: invalid}))
		require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	}
	_, err := svc.GetSession(resource.SessionRef{Namespace: "demo", Name: "invalid"})
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Zero(t, driver.starts)
	require.Empty(t, driver.opens)
	created, err := svc.CreateSession(ctx, annotatedSession("one", nil))
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	_, err = svc.PatchAnnotations(ctx, ref, map[string]*string{titleKey: new(" "), "other": new("not written")})
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	saved, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, created, saved)
	require.Zero(t, meta.updates)
	require.Empty(t, driver.writes)
}
