package service

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

var errImportWrite = errors.New("fixture import write interrupted")

type importFaultHistory struct {
	*eventfile.Store
	fault    bool
	hideRows bool
	seen     string
}

func (history *importFaultHistory) Append(uid string, batch []events.SessionEvent) (*string, error) {
	history.seen = uid
	last, err := history.Store.Append(uid, batch)
	if err == nil && history.fault {
		history.fault = false
		return nil, errImportWrite
	}
	return last, err
}

func (history *importFaultHistory) ListHistory(uid string, query store.HistoryQuery) (store.HistoryPage, error) {
	page, err := history.Store.ListHistory(uid, query)
	if history.hideRows {
		page.Events, page.Next = nil, ""
	}
	return page, err
}

type importFaultMeta struct {
	metastore.MetaStore
	lostReserve, lostOffline bool
}

func (meta *importFaultMeta) CreateSession(candidate resource.Session) (resource.Session, error) {
	session, err := meta.MetaStore.CreateSession(candidate)
	if err == nil && meta.lostReserve {
		return resource.Session{}, errImportWrite
	}
	return session, err
}

func (meta *importFaultMeta) UpdateSession(candidate resource.Session) (resource.Session, error) {
	session, err := meta.MetaStore.UpdateSession(candidate)
	if err == nil && candidate.Status.State == "offline" && meta.lostOffline {
		return resource.Session{}, errImportWrite
	}
	return session, err
}

type serviceImportCore struct {
	runtime.Core
	result runtime.ImportHistory
	err    error
}

func (core *serviceImportCore) ReadImportHistory(context.Context, string, runtime.SessionSpec) (runtime.ImportHistory, error) {
	return core.result, core.err
}

type serviceImportFactory struct{ core *serviceImportCore }

func (factory serviceImportFactory) New(string, runtime.Config) (runtime.Core, error) {
	return factory.core, nil
}
func (serviceImportFactory) Validate(runtime.Config) error            { return nil }
func (serviceImportFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func importStores(t *testing.T, dir, authority string) (backend.Store, *eventfile.Store) {
	t.Helper()
	meta, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
	require.NoError(t, err)
	history, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, errors.Join(history.Close(), meta.Close())) })
	return meta, history
}

func startImportTestService(t *testing.T, meta metastore.MetaStore, history EventStore, core *serviceImportCore) *Service {
	t.Helper()
	core.Core = runtimefixture.New(&pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)})
	registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": serviceImportFactory{core}})
	svc := NewWithOptions(meta, history, registry, Options{})
	require.NoError(t, svc.Prepare(t.Context()))
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	return svc
}

func TestImportDoesNotPublishOnCheckpointAlone(t *testing.T) {
	meta, disk := importStores(t, t.TempDir(), "sqlite")
	history := &importFaultHistory{Store: disk, hideRows: true}
	core := &serviceImportCore{result: runtime.ImportHistory{Facts: []runtime.ImportFact{{
		RecordID: "one", ParentID: "turn", Payload: agent.AgentMessage{MessageID: "one", Content: []agent.ContentBlock{events.Text("one")}},
	}}}}
	svc := startImportTestService(t, meta, history, core)
	metadata := resource.Metadata{Namespace: "demo", Name: "imported"}
	spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"}
	_, err := svc.ImportSession(t.Context(), metadata, spec, "native")
	var issue *runtime.OperationError
	require.ErrorAs(t, err, &issue)
	require.Equal(t, "import_history_delivery_unverified", issue.Reason)
	_, err = meta.GetSession(resource.SessionRef{NativeID: "native"})
	require.ErrorIs(t, err, store.ErrNotFound)
	history.hideRows = false
	saved, err := svc.ImportSession(t.Context(), metadata, spec, "native")
	require.NoError(t, err)
	require.EqualValues(t, "offline", saved.Status.State)
}

func TestImportWriteFailureReleasesBothKeysAndReadsLostCommit(t *testing.T) {
	for _, authority := range []string{"sqlite", "file"} {
		t.Run(authority, func(t *testing.T) {
			dir := t.TempDir()
			meta, disk := importStores(t, dir, authority)
			faultMeta := &importFaultMeta{MetaStore: meta, lostReserve: true, lostOffline: true}
			history := &importFaultHistory{Store: disk, fault: true}
			core := &serviceImportCore{result: runtime.ImportHistory{Facts: []runtime.ImportFact{{
				RecordID: "one", ParentID: "turn", Payload: agent.AgentMessage{MessageID: "one", Content: []agent.ContentBlock{events.Text("one")}},
			}}}}
			svc := startImportTestService(t, faultMeta, history, core)
			metadata := resource.Metadata{Namespace: "demo", Name: "imported"}
			spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work", DisableNativeEvents: true}
			_, err := svc.ImportSession(t.Context(), metadata, spec, "native")
			require.ErrorIs(t, err, errImportWrite)
			oldUID := history.seen
			require.NotEmpty(t, oldUID)
			require.NoDirExists(t, filepath.Join(dir, "sessions", "demo", "imported", "eventlogs", oldUID))
			for _, ref := range []resource.SessionRef{{Namespace: "demo", Name: "imported"}, {NativeID: "native"}, {SessionID: oldUID}} {
				_, err := meta.GetSession(ref)
				require.ErrorIs(t, err, store.ErrNotFound)
			}
			removed, err := disk.ListHistory(oldUID, store.HistoryQuery{})
			require.NoError(t, err)
			require.Empty(t, removed.Events)
			require.Nil(t, removed.SyncedEventID)

			retried, err := svc.ImportSession(t.Context(), metadata, spec, "native")
			require.NoError(t, err)
			require.NotEqual(t, oldUID, retried.Metadata.UID)
			require.False(t, retried.Recovery.ImportPending)
			require.EqualValues(t, "offline", retried.Status.State)
			require.True(t, retried.Spec.DisableNativeEvents)
			for _, uid := range []string{oldUID, retried.Metadata.UID} {
				require.NoError(t, svc.discardImport(resource.SessionRef{SessionID: uid}))
			}
			ref := resource.SessionRef{NativeID: "native"}
			saved, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, retried.Metadata.UID, saved.Metadata.UID)
			page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
			require.NoError(t, err)
			require.Len(t, page.Events, 1)
		})
	}
}

func TestImportRestartDiscardsOnlyPendingUID(t *testing.T) {
	for _, authority := range []string{"sqlite", "file"} {
		t.Run(authority, func(t *testing.T) {
			dir := t.TempDir()
			meta, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
			require.NoError(t, err)
			disk, err := eventfile.Open(dir, false)
			require.NoError(t, err)
			pending, complete := uuid.NewString(), uuid.NewString()
			for _, uid := range []string{pending, complete} {
				placeholder, err := meta.CreateSession(resource.Session{
					Metadata: resource.Metadata{Namespace: "demo", Name: "name-" + uid},
					Spec:     resource.SessionSpec{RuntimeRef: "agent"},
					Status:   resource.SessionStatus{SessionID: uid, NativeID: "native-" + uid, State: "opening"},
					Recovery: resource.SessionRecovery{ImportPending: true},
				})
				require.NoError(t, err)
				fact, err := events.NewEvent(dialogueBase(placeholder, uuid.NewString(), uid),
					events.AgentMessage{MessageID: uid, Content: []agent.ContentBlock{events.Text("saved")}}, events.NewSource())
				require.NoError(t, err)
				_, err = disk.Append(uid, []events.SessionEvent{fact})
				require.NoError(t, err)
				if uid == complete {
					placeholder.Recovery.ImportPending = false
					placeholder.Status.State = "offline"
					_, err = meta.UpdateSession(placeholder)
					require.NoError(t, err)
				}
			}
			require.NoError(t, errors.Join(disk.Close(), meta.Close()))

			meta, disk = importStores(t, dir, authority)
			core := &serviceImportCore{}
			svc := startImportTestService(t, meta, disk, core)
			_, err = meta.GetSession(resource.SessionRef{SessionID: pending})
			require.ErrorIs(t, err, store.ErrNotFound)
			require.NoDirExists(t, filepath.Join(dir, "sessions", "demo", "name-"+pending, "eventlogs", pending))
			page, err := disk.ListHistory(complete, store.HistoryQuery{})
			require.NoError(t, err)
			require.Len(t, page.Events, 1)

			spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"}
			retry, err := svc.ImportSession(t.Context(), resource.Metadata{Namespace: "demo", Name: "name-" + pending}, spec, "native-"+pending)
			require.NoError(t, err)
			require.NotEqual(t, pending, retry.Metadata.UID)
			page, err = svc.ListHistoryEvents(resource.SessionRef{NativeID: "native-" + pending}, store.HistoryQuery{})
			require.NoError(t, err)
			require.Empty(t, page.Events)
		})
	}
}

func TestImportKeepsUnreleasedHandoffNativeReservation(t *testing.T) {
	meta, disk := importStores(t, t.TempDir(), "sqlite")
	svc := startImportTestService(t, meta, disk, &serviceImportCore{})
	current, err := meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "handoff"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
		Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "previous", State: "offline"},
		Recovery: resource.SessionRecovery{RuntimeUID: "original-runtime"},
	})
	require.NoError(t, err)
	current.Recovery.Previous = map[string]resource.SessionTarget{"agent": {
		RuntimeUID: current.Recovery.RuntimeUID, NativeID: current.Status.NativeID, Spec: current.Spec.SessionSpec,
	}}
	current.Recovery.Route++
	current.Recovery.RuntimeUID = "target-runtime"
	current.Spec.RuntimeRef = "target"
	current.Status.NativeID = "current"
	current, err = meta.UpdateSession(current)
	require.NoError(t, err)
	metadata := resource.Metadata{Namespace: "demo", Name: "imported"}
	spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"}
	_, err = svc.ImportSession(t.Context(), metadata, spec, "previous")
	require.ErrorIs(t, err, store.ErrConflict)
	previous := current.Recovery.Previous["agent"]
	previous.ReleaseConfirmed = true
	current.Recovery.Previous["agent"] = previous
	_, err = meta.UpdateSession(current)
	require.NoError(t, err)
	resumed, err := svc.ImportSession(t.Context(), metadata, spec, "previous")
	require.NoError(t, err)
	require.Equal(t, "previous", resumed.Status.NativeID)
	saved, err := svc.GetSession(resource.SessionRef{NativeID: "current"})
	require.NoError(t, err)
	require.Equal(t, "previous", saved.Recovery.Previous["agent"].NativeID)
}
