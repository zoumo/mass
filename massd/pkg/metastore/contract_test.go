package metastore_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
)

type MetaStoreSuite struct {
	suite.Suite
	backend string
}

func open(t *testing.T, name string) (backend.Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := backend.Open(dir, metastore.Config{Backend: name}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s, dir
}

func testSessionID(nativeID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(nativeID)).String()
}

func session(ns, name, nativeID string) resource.Session {
	return resource.Session{Metadata: resource.Metadata{Namespace: ns, Name: name}, Spec: resource.SessionSpec{RuntimeRef: "codex", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}}, Status: resource.SessionStatus{SessionID: testSessionID(nativeID), NativeID: nativeID, State: events.Unknown}}
}

func TestSessionAnnotationsSurviveMetaStoreReopen(t *testing.T) {
	for _, name := range []string{"file", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			titleKey := resource.SessionTitleAnnotation
			meta, dir := open(t, name)
			input := session("demo", "one", "annotations-native")
			input.Metadata.Annotations = map[string]string{titleKey: "初始 标题", "keep": "original"}
			created, err := meta.CreateSession(input)
			require.NoError(t, err)
			require.NoError(t, meta.Close())

			config := metastore.Config{Backend: name}
			reopened, err := backend.Open(dir, config, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			ref := resource.SessionRef{SessionID: input.Status.SessionID}
			saved, err := reopened.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, input.Metadata.Annotations, saved.Metadata.Annotations)
			saved.Metadata.Annotations[titleKey] = "新 标题"
			renamed, err := reopened.UpdateSession(saved)
			require.NoError(t, err)
			require.Equal(t, created.Metadata.Generation, renamed.Metadata.Generation)
			require.NotEqual(t, created.Metadata.ResourceVersion, renamed.Metadata.ResourceVersion)
			delete(created.Metadata.Annotations, "keep")
			_, err = reopened.UpdateSession(created)
			require.ErrorIs(t, err, store.ErrConflict)
			require.NoError(t, reopened.Close())

			reader, err := backend.Open(dir, config, true)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			saved, err = reader.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, map[string]string{titleKey: "新 标题", "keep": "original"}, saved.Metadata.Annotations)
			require.Equal(t, renamed, saved)
		})
	}
}

func TestSessionHandoffRetiredNativeReservationSurvivesStartup(t *testing.T) {
	for _, authority := range []string{"file", "sqlite"} {
		t.Run(authority, func(t *testing.T) {
			meta, dir := open(t, authority)
			owner, err := meta.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "codex"}, Spec: resource.RuntimeSpec{Type: "codex"}})
			require.NoError(t, err)
			initial := session("demo", "one", "old-native")
			initial.Status.State = events.Idle
			initial.Recovery.RuntimeUID = owner.Metadata.UID
			initial, err = meta.CreateSession(initial)
			require.NoError(t, err)
			current := initial
			current.Status.NativeID = "current-native"
			current.Recovery.Route++
			current.Recovery.Retired = map[uint64]resource.RetiredSessionTarget{
				initial.Recovery.Route: {RuntimeRef: owner.Metadata.Name, RuntimeUID: owner.Metadata.UID, NativeID: initial.Status.NativeID},
			}
			current, err = meta.UpdateSession(current)
			require.NoError(t, err)
			require.NoError(t, meta.Close())

			reopened, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			history, err := eventfile.Open(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, history.Close()) })
			api := service.NewWithOptions(reopened, history, runtime.NewCoreRegistry(nil), service.Options{})
			require.NoError(t, api.Prepare(t.Context()))

			nativeRef := resource.SessionRef{NativeID: initial.Status.NativeID}
			_, err = reopened.GetSession(nativeRef)
			require.ErrorIs(t, err, store.ErrNotFound)
			current, err = reopened.GetSession(resource.SessionRef{NativeID: current.Status.NativeID})
			require.NoError(t, err)
			require.Equal(t, initial.Metadata.UID, current.Metadata.UID)
			require.Equal(t, "state_unconfirmed_after_restart", current.Status.Reason)
			retired, exists := current.Recovery.Retired[initial.Recovery.Route]
			require.True(t, exists)
			require.False(t, retired.ReleaseConfirmed)

			claim := session("demo", "claim", initial.Status.NativeID)
			claim.Status.SessionID = uuid.NewString()
			claim.Status.State = "opening"
			claim.Recovery.ImportPending = true
			_, err = reopened.CreateSession(claim)
			require.ErrorIs(t, err, store.ErrConflict)

			retired.ReleaseConfirmed = true
			current.Recovery.Retired[initial.Recovery.Route] = retired
			_, err = reopened.UpdateSession(current)
			require.NoError(t, err)
			imported, err := reopened.CreateSession(claim)
			require.NoError(t, err)
			require.NotEqual(t, initial.Metadata.UID, imported.Metadata.UID)
			require.True(t, imported.Recovery.ImportPending)
		})
	}
}

func TestSessionHandoffReservesCurrentAndPreviousNativeIDs(t *testing.T) {
	for _, storeKind := range []string{"file", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			meta, dir := open(t, storeKind)
			sourceRuntime, err := meta.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "codex"}, Spec: resource.RuntimeSpec{Type: "codex"}})
			require.NoError(t, err)
			targetRuntime, err := meta.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "claude"}, Spec: resource.RuntimeSpec{Type: "claude"}})
			require.NoError(t, err)
			first := session("demo", "one", "first-native")
			first.Recovery.RuntimeUID = sourceRuntime.Metadata.UID
			first, err = meta.CreateSession(first)
			require.NoError(t, err)
			other := session("demo", "two", "occupied-native")
			other.Spec.RuntimeRef = "unrelated"
			other, err = meta.CreateSession(other)
			require.NoError(t, err)

			next := first
			next.Spec.RuntimeRef = "claude"
			next.Status.NativeID = other.Status.NativeID
			next.Recovery.Route = 1
			next.Recovery.RuntimeUID = targetRuntime.Metadata.UID
			next.Recovery.Previous = map[string]resource.SessionTarget{
				"codex": {NativeID: first.Status.NativeID, RuntimeUID: first.Recovery.RuntimeUID, RuntimeGeneration: 1, Spec: first.Spec.SessionSpec},
			}
			_, err = meta.UpdateSession(next)
			require.ErrorIs(t, err, store.ErrConflict)
			next.Status.NativeID = "second-native"
			saved, err := meta.UpdateSession(next)
			require.NoError(t, err)
			require.Equal(t, first.Metadata.UID, saved.Metadata.UID)
			require.Equal(t, first.Metadata.Generation+1, saved.Metadata.Generation)
			require.NoError(t, meta.Close())

			reopened, err := backend.Open(dir, metastore.Config{Backend: storeKind}, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			ref := resource.SessionRef{SessionID: saved.Status.SessionID}
			current, err := reopened.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, saved, current)
			claim := session("demo", "claim", first.Status.NativeID)
			claim.Status.SessionID = uuid.NewString()
			_, err = reopened.CreateSession(claim)
			require.ErrorIs(t, err, store.ErrConflict)
			_, err = reopened.UpdateSession(first)
			require.Error(t, err)
			current, err = reopened.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, saved, current)
			require.ErrorIs(t, reopened.DeleteRuntime("missing", "stale"), store.ErrNotFound)
			require.ErrorIs(t, reopened.DeleteRuntime("codex", "stale"), store.ErrConflict)
			require.ErrorIs(t, reopened.DeleteRuntime("codex", sourceRuntime.Metadata.ResourceVersion), runtime.ErrFailedPrecondition)
			require.ErrorIs(t, reopened.DeleteRuntime("claude", "stale"), store.ErrConflict)
			require.ErrorIs(t, reopened.DeleteRuntime("claude", targetRuntime.Metadata.ResourceVersion), runtime.ErrFailedPrecondition)
			for _, expected := range []resource.Runtime{sourceRuntime, targetRuntime} {
				retained, err := reopened.GetRuntime(expected.Metadata.Name)
				require.NoError(t, err)
				require.Equal(t, expected, retained)
			}
			current, err = reopened.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, saved, current)
			current.Spec.Archived = true
			current, err = reopened.UpdateSession(current)
			require.NoError(t, err)
			require.True(t, current.Spec.Archived)
			require.ErrorIs(t, reopened.DeleteRuntime("codex", sourceRuntime.Metadata.ResourceVersion), runtime.ErrFailedPrecondition)
			require.ErrorIs(t, reopened.DeleteRuntime("claude", targetRuntime.Metadata.ResourceVersion), runtime.ErrFailedPrecondition)
			unreferenced, err := reopened.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "unused"}, Spec: sourceRuntime.Spec})
			require.NoError(t, err)
			require.NoError(t, reopened.DeleteRuntime("unused", unreferenced.Metadata.ResourceVersion))
			_, err = reopened.GetRuntime("unused")
			require.ErrorIs(t, err, store.ErrNotFound)
		})
	}
}

func (metaSuite *MetaStoreSuite) TestAtomicIdentityAndWriterOwnership() {
	t := metaSuite.T()
	s, dir := open(t, metaSuite.backend)
	_, err := backend.Open(dir, metastore.Config{Backend: metaSuite.backend}, false)
	require.Error(t, err, "a second file Store cannot create an independent writer cache")
	for _, mode := range []string{"name", "native-id"} {
		metaSuite.Run(mode, func() {
			subT := metaSuite.T()
			var winners atomic.Int32
			var wg sync.WaitGroup
			for i := range 24 {
				wg.Go(func() {
					ns, name, id := "default", fmt.Sprintf("demo-%s-%d", mode, i), fmt.Sprintf("native-%s-%d", mode, i)
					if mode == "name" {
						name = "same-name"
					} else {
						id = "same-native-id"
					}
					record := session(ns, name, id)
					record.Status.SessionID = uuid.NewString()
					_, err := s.CreateSession(record)
					if err == nil {
						winners.Add(1)
					} else if !errors.Is(err, store.ErrConflict) {
						subT.Errorf("unexpected create error: %v", err)
					}
				})
			}
			wg.Wait()
			require.EqualValues(subT, 1, winners.Load())
		})
	}
	sameNative := session("other", "other", "same-native-id")
	sameNative.Status.SessionID = uuid.NewString()
	_, err = s.CreateSession(sameNative)
	require.ErrorIs(t, err, store.ErrConflict, "native identity is global across namespace/name")
	readonly, err := backend.Open(dir, metastore.Config{Backend: metaSuite.backend}, true)
	require.NoError(t, err)
	defer readonly.Close()
	_, err = readonly.CreateSession(session("other", "new", "fresh"))
	require.ErrorIs(t, err, store.ErrReadOnly)
}

func (metaSuite *MetaStoreSuite) TestResourceVersionsSnapshotsAndEncoding() {
	t := metaSuite.T()
	s, dir := open(t, metaSuite.backend)
	large := json.Number("9007199254740993")
	input := resource.Runtime{
		Metadata: resource.Metadata{Name: "codex"},
		Spec:     resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"nested": map[string]any{"value": "one"}, "large": large}},
		Status:   resource.RuntimeStatus{State: "stopped"},
	}
	r, err := s.CreateRuntime(input)
	require.NoError(t, err)
	require.Equal(t, large, r.Spec.Config["large"])
	input.Status.State = "running"
	_, err = s.CreateRuntime(input)
	require.ErrorIs(t, err, store.ErrConflict)
	initial := r
	r.Spec.Config["nested"].(map[string]any)["value"] = "local mutation"
	stored, err := s.GetRuntime("codex")
	require.NoError(t, err)
	require.Equal(t, "stopped", stored.Status.State)
	require.Equal(t, "one", stored.Spec.Config["nested"].(map[string]any)["value"])
	stored.Status.State = "running"
	status, err := s.UpdateRuntime(stored)
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Metadata.Generation)
	require.NotEqual(t, initial.Metadata.ResourceVersion, status.Metadata.ResourceVersion)
	stale := initial
	stale.Status.State = "unknown"
	_, err = s.UpdateRuntime(stale)
	require.ErrorIs(t, err, store.ErrConflict)
	status.Spec.Config["nested"].(map[string]any)["value"] = "two"
	next, err := s.UpdateRuntime(status)
	require.NoError(t, err)
	require.EqualValues(t, 2, next.Metadata.Generation)
	same, err := s.UpdateRuntime(next)
	require.NoError(t, err)
	require.Equal(t, next, same)
	invalid := same
	invalid.Metadata.Generation++
	_, err = s.UpdateRuntime(invalid)
	require.Error(t, err)
	for _, bad := range []any{make(chan int), func() {}, struct{ Hidden string }{Hidden: "cannot silently omit or coerce"}, []byte("binary")} {
		_, err = s.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "bad"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"value": bad}}})
		require.Error(t, err)
		_, err = s.GetRuntime("bad")
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	require.NoError(t, s.Close())
	reopened, err := backend.Open(dir, metastore.Config{Backend: metaSuite.backend}, true)
	require.NoError(t, err)
	defer reopened.Close()
	saved, err := reopened.GetRuntime("codex")
	require.NoError(t, err)
	require.Equal(t, next, saved)
}

func (metaSuite *MetaStoreSuite) TestSessionVersionsAndSnapshots() {
	t := metaSuite.T()
	s, _ := open(t, metaSuite.backend)
	input := session("one", "demo", "native")
	input.Spec.Config = &runtime.InitialSessionConfig{Model: "initial"}
	input.Status.RuntimeGeneration = 9007199254740993
	saved, err := s.CreateSession(input)
	require.NoError(t, err)
	input.Spec.Config.Model = "local"
	require.Equal(t, "initial", saved.Spec.Config.Model)
	require.EqualValues(t, 1, saved.Metadata.Generation)
	require.NotEmpty(t, saved.Metadata.ResourceVersion)

	ref := resource.SessionRef{Namespace: "one", Name: "demo"}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			next := saved
			next.Status.State = "offline"
			_, err := s.UpdateSession(next)
			if err == nil {
				winners.Add(1)
			} else if !errors.Is(err, store.ErrConflict) {
				t.Errorf("unexpected update error: %v", err)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, winners.Load())
	current, err := s.GetSession(ref)
	require.NoError(t, err)
	require.EqualValues(t, "offline", current.Status.State)
	require.Equal(t, saved.Metadata.Generation, current.Metadata.Generation)
	require.NotEqual(t, saved.Metadata.ResourceVersion, current.Metadata.ResourceVersion)
	stale := current
	stale.Metadata.ResourceVersion = saved.Metadata.ResourceVersion
	_, err = s.UpdateSession(stale)
	require.ErrorIs(t, err, store.ErrConflict, "the version is required even if the content is unchanged")

	for _, mutate := range []func(*resource.Session){
		func(r *resource.Session) { r.Metadata.UID = "other" },
		func(r *resource.Session) { r.Metadata.CreatedAt = r.Metadata.CreatedAt.AddDate(0, 0, 1) },
		func(r *resource.Session) { r.Metadata.Generation++ },
		func(r *resource.Session) { r.Status.SessionID = "other" },
	} {
		invalid := current
		mutate(&invalid)
		_, err := s.UpdateSession(invalid)
		require.ErrorContains(t, err, "immutable")
	}
	current.Spec.Config.Model = "updated"
	updated, err := s.UpdateSession(current)
	require.NoError(t, err)
	require.EqualValues(t, 2, updated.Metadata.Generation)
	require.Equal(t, saved.Metadata.UID, updated.Metadata.UID)
	require.Equal(t, saved.Metadata.CreatedAt, updated.Metadata.CreatedAt)
	require.NotEqual(t, current.Metadata.ResourceVersion, updated.Metadata.ResourceVersion)
	same, err := s.UpdateSession(updated)
	require.NoError(t, err)
	require.Equal(t, updated, same)
	same.Spec.Config.Model = "local"
	require.Equal(t, "updated", updated.Spec.Config.Model)
	acrossRefs, err := s.GetSession(resource.SessionRef{SessionID: testSessionID("native")})
	require.NoError(t, err)
	require.Equal(t, updated, acrossRefs)
	require.Equal(t, input.Status.RuntimeGeneration, acrossRefs.Status.RuntimeGeneration)
}

func (metaSuite *MetaStoreSuite) TestCapabilityAndToolSnapshotsAfterReopen() {
	t := metaSuite.T()
	s, dir := open(t, metaSuite.backend)
	input := session("one", "tools", "native")
	input.Spec.Tools = &runtime.ToolOptions{Elicitation: new(false), DisableSubagents: new(false)}
	createdRuntime, err := s.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: input.Spec.RuntimeRef},
		Spec: resource.RuntimeSpec{
			Type: "codex", Tools: &runtime.ToolOptions{DisableSubagents: new(true)},
		},
	})
	require.NoError(t, err)
	*createdRuntime.Spec.Tools.DisableSubagents = false
	input.Status.Capabilities = &agent.Capabilities{
		Prompt:      &agent.PromptCapabilities{},
		Elicitation: &agent.ElicitationCapabilities{URL: true},
	}
	input.Status.EffectiveTools = &agent.EffectiveTools{RestrictLocal: true}
	created, err := s.CreateSession(input)
	require.NoError(t, err)
	require.Nil(t, created.Status.Capabilities.Prompt)
	created.Status.Capabilities.Elicitation.URL = false
	created.Status.EffectiveTools.RestrictLocal = false
	*created.Spec.Tools.Elicitation = true
	*created.Spec.Tools.DisableSubagents = true
	require.NoError(t, s.Close())

	reopened, err := backend.Open(dir, metastore.Config{Backend: metaSuite.backend}, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	saved, err := reopened.GetSession(resource.SessionRef{SessionID: testSessionID("native")})
	require.NoError(t, err)
	require.Equal(t, input.Spec.Tools, saved.Spec.Tools)
	savedRuntime, err := reopened.GetRuntime(input.Spec.RuntimeRef)
	require.NoError(t, err)
	require.NotNil(t, savedRuntime.Spec.Tools.DisableSubagents)
	require.True(t, *savedRuntime.Spec.Tools.DisableSubagents)
	require.Equal(t, &agent.Capabilities{Elicitation: &agent.ElicitationCapabilities{URL: true}}, saved.Status.Capabilities)
	require.Equal(t, input.Status.EffectiveTools, saved.Status.EffectiveTools)
}

func (metaSuite *MetaStoreSuite) TestFullDirectoryCursorsAndConditionalDelete() {
	t := metaSuite.T()
	s, dir := open(t, metaSuite.backend)
	for _, v := range []struct{ ns, name, id, state string }{{"z", "a", "native-z", "offline"}, {"a", "z", "native-a-z", "unknown"}, {"a", "a", "native-a-a", "idle"}} {
		r := session(v.ns, v.name, v.id)
		r.Status.State = events.SessionState(v.state)
		_, err := s.CreateSession(r)
		require.NoError(t, err)
	}
	all, err := s.ListSessions(resource.SessionQuery{})
	require.NoError(t, err)
	require.Len(t, all.Items, 3)
	require.Equal(t, []string{testSessionID("native-a-a"), testSessionID("native-a-z"), testSessionID("native-z")}, []string{all.Items[0].Status.SessionID, all.Items[1].Status.SessionID, all.Items[2].Status.SessionID})
	first, err := s.ListSessions(resource.SessionQuery{Namespace: "a", Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, first.Next)
	_, err = s.ListSessions(resource.SessionQuery{After: first.Next})
	require.Error(t, err, "cursor binds namespace")
	_, err = s.ListSessions(resource.SessionQuery{Limit: -1})
	require.Error(t, err)
	offline, err := s.ListSessions(resource.SessionQuery{State: "offline"})
	require.NoError(t, err)
	require.Len(t, offline.Items, 1)
	r := all.Items[0]
	// Re-read confirms failed conditional deletion had no effect.
	err = s.DeleteSession(resource.SessionRef{SessionID: r.Status.SessionID}, "wrong")
	require.ErrorIs(t, err, store.ErrConflict)
	_, err = s.GetSession(resource.SessionRef{SessionID: r.Status.SessionID})
	require.NoError(t, err)
	require.NoError(t, s.Close())
	reopened, err := backend.Open(dir, metastore.Config{Backend: metaSuite.backend}, false)
	require.NoError(t, err)
	defer reopened.Close()
	last, err := reopened.ListSessions(resource.SessionQuery{Namespace: "a", After: first.Next, Limit: 20})
	require.NoError(t, err)
	require.Len(t, last.Items, 1)
	require.Equal(t, testSessionID("native-a-z"), last.Items[0].Status.SessionID)
	require.Empty(t, last.Next)
	// The legacy index path is unused; directory pagination survives reopening.
	_, err = os.Stat(filepath.Join(dir, "index.sqlite"))
	require.True(t, os.IsNotExist(err))
	require.ErrorIs(t, reopened.DeleteSession(resource.SessionRef{SessionID: r.Status.SessionID}, r.Metadata.ResourceVersion), runtime.ErrFailedPrecondition)
	retained, err := reopened.GetSession(resource.SessionRef{SessionID: r.Status.SessionID})
	require.NoError(t, err)
	require.Equal(t, r, retained)
	named := resource.SessionRef{Namespace: "a", Name: "z"}
	require.ErrorIs(t, reopened.DeleteSession(named, "stale"), store.ErrConflict)
	both := named
	both.SessionID = last.Items[0].Status.SessionID
	require.ErrorIs(t, reopened.DeleteSession(both, last.Items[0].Metadata.ResourceVersion), runtime.ErrInvalidArgument)
	require.ErrorIs(t, reopened.DeleteSession(named, last.Items[0].Metadata.ResourceVersion), runtime.ErrFailedPrecondition)
	runtimeRecord, err := reopened.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "offline"}, Spec: resource.RuntimeSpec{Type: "codex"}, Status: resource.RuntimeStatus{State: "stopped"}})
	require.NoError(t, err)
	runtimes, err := reopened.ListRuntimes(resource.RuntimeQuery{Type: "codex", State: "stopped"})
	require.NoError(t, err)
	require.Len(t, runtimes, 1)
	require.ErrorIs(t, reopened.DeleteRuntime("offline", "stale"), store.ErrConflict)
	require.NoError(t, reopened.DeleteRuntime("offline", runtimeRecord.Metadata.ResourceVersion))
}

func (metaSuite *MetaStoreSuite) TestSessionKeysetFiltersAndPageSize() {
	t := metaSuite.T()
	s, _ := open(t, metaSuite.backend)
	for _, row := range []struct{ ns, name, id, runtimeName, state string }{
		{"two", "a", "two-a", "codex", "offline"},
		{"one", "a", "one-a", "codex", "offline"},
		{"one", "b", "one-b", "claude", "offline"},
		{"one", "ab", "one-ab", "codex", "running"},
		{"two", "b", "two-b", "codex", "offline"},
	} {
		record := session(row.ns, row.name, row.id)
		record.Spec.RuntimeRef = row.runtimeName
		record.Status.State = events.SessionState(row.state)
		_, err := s.CreateSession(record)
		require.NoError(t, err)
	}

	query := resource.SessionQuery{RuntimeRef: "codex", State: "offline", Limit: 1}
	first, err := s.ListSessions(query)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.Equal(t, testSessionID("one-a"), first.Items[0].Status.SessionID)
	require.NotEmpty(t, first.Next)

	for _, invalid := range []resource.SessionQuery{
		{RuntimeRef: "codex", State: "running"},
		{RuntimeRef: "claude", State: "offline"},
		{RuntimeRef: "codex", State: "offline", SessionID: testSessionID("two-a")},
	} {
		invalid.After = first.Next
		_, err := s.ListSessions(invalid)
		require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	}

	query.After = first.Next
	query.Limit = math.MaxInt
	last, err := s.ListSessions(query)
	require.NoError(t, err)
	require.Len(t, last.Items, 2)
	require.Equal(t, testSessionID("two-a"), last.Items[0].Status.SessionID)
	require.Equal(t, testSessionID("two-b"), last.Items[1].Status.SessionID)
	require.Empty(t, last.Next)

	byID, err := s.ListSessions(resource.SessionQuery{Namespace: "two", SessionID: testSessionID("two-b"), RuntimeRef: "codex", State: "offline"})
	require.NoError(t, err)
	require.Equal(t, last.Items[1:], byID.Items)
	require.Empty(t, byID.Next)
}

func (metaSuite *MetaStoreSuite) TestRuntimeListFiltersAndOrder() {
	t := metaSuite.T()
	s, _ := open(t, metaSuite.backend)
	for _, row := range []struct{ name, driverType, state string }{
		{"z", "codex", "stopped"},
		{"c", "claude", "stopped"},
		{"b", "codex", "running"},
		{"a", "codex", "stopped"},
	} {
		_, err := s.CreateRuntime(resource.Runtime{
			Metadata: resource.Metadata{Name: row.name},
			Spec:     resource.RuntimeSpec{Type: row.driverType},
			Status:   resource.RuntimeStatus{State: row.state},
		})
		require.NoError(t, err)
	}
	items, err := s.ListRuntimes(resource.RuntimeQuery{Type: "codex", State: "stopped"})
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Equal(t, "a", items[0].Metadata.Name)
	require.Equal(t, "z", items[1].Metadata.Name)
}

func TestMetaStoreContract(t *testing.T) {
	for _, name := range []string{"sqlite", "file"} {
		t.Run(name, func(t *testing.T) { suite.Run(t, &MetaStoreSuite{backend: name}) })
	}
}

func (metaSuite *MetaStoreSuite) TestSessionArchivePagesAndPersistence() {
	t := metaSuite.T()
	s, dir := open(t, metaSuite.backend)
	firstInput := session("one", "a", "unarchived")
	firstInput.Status.State = "offline"
	first, err := s.CreateSession(firstInput)
	require.NoError(t, err)
	require.False(t, first.Spec.Archived)

	var archived []resource.Session
	for _, ns := range []string{"one", "two"} {
		input := session(ns, "z", ns+"-archived")
		input.Status.State = "offline"
		created, err := s.CreateSession(input)
		require.NoError(t, err)
		updated := created
		updated.Spec.Archived = true
		updated, err = s.UpdateSession(updated)
		require.NoError(t, err)
		require.True(t, updated.Spec.Archived)
		require.Equal(t, created.Metadata.Generation, updated.Metadata.Generation)
		require.NotEqual(t, created.Metadata.ResourceVersion, updated.Metadata.ResourceVersion)
		_, err = s.UpdateSession(created)
		require.ErrorIs(t, err, store.ErrConflict)
		archived = append(archived, updated)
	}

	query := resource.SessionQuery{RuntimeRef: "codex", State: "offline", Archive: resource.SessionArchiveOnly, Limit: 1}
	page, err := s.ListSessions(query)
	require.NoError(t, err)
	require.Equal(t, archived[:1], page.Items)
	require.NotEmpty(t, page.Next)
	query.After = page.Next
	query.Archive = resource.SessionArchiveAll
	_, err = s.ListSessions(query)
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	query.Archive = resource.SessionArchiveOnly
	query.Limit = 5
	page, err = s.ListSessions(query)
	require.NoError(t, err)
	require.Equal(t, archived[1:], page.Items)
	require.Empty(t, page.Next)

	require.NoError(t, s.Close())
	reader, err := backend.Open(dir, metastore.Config{Backend: metaSuite.backend}, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	for _, mode := range []resource.SessionArchiveFilter{"", resource.SessionArchiveAll, resource.SessionArchiveExclude, resource.SessionArchiveOnly} {
		page, err := reader.ListSessions(resource.SessionQuery{Namespace: "one", Archive: mode})
		require.NoError(t, err)
		switch mode {
		case resource.SessionArchiveOnly:
			require.Equal(t, archived[:1], page.Items)
		case resource.SessionArchiveExclude:
			require.Equal(t, []resource.Session{first}, page.Items)
		default:
			require.Equal(t, []resource.Session{first, archived[0]}, page.Items)
		}
		require.Empty(t, page.Next)
	}
	_, err = reader.ListSessions(resource.SessionQuery{Archive: "invalid"})
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
}

func TestRejectIllegalPersistentSessionIDs(t *testing.T) {
	for _, name := range []string{"sqlite", "file"} {
		t.Run(name, func(t *testing.T) {
			for _, id := range []string{".", ".."} {
				t.Run(id, func(t *testing.T) {
					st, err := backend.Open(t.TempDir(), metastore.Config{Backend: name}, false)
					require.NoError(t, err)
					defer st.Close()
					_, err = st.CreateSession(session("default", "demo", id))
					require.Error(t, err)
				})
			}
		})
	}
}

func TestRejectArchivedSessionState(t *testing.T) {
	for _, name := range []string{"sqlite", "file"} {
		t.Run(name, func(t *testing.T) {
			s, dir := open(t, name)
			created, err := s.CreateSession(session("default", "saved", "native"))
			require.NoError(t, err)
			invalid := created
			invalid.Status.State = "archived"

			_, err = s.UpdateSession(invalid)
			require.ErrorIs(t, err, runtime.ErrInvalidArgument)
			_, err = s.ListSessions(resource.SessionQuery{State: invalid.Status.State})
			require.ErrorIs(t, err, runtime.ErrInvalidArgument)
			forged := session("default", "forged", "forged-id")
			forged.Status.State = invalid.Status.State
			_, err = s.CreateSession(forged)
			require.ErrorIs(t, err, runtime.ErrInvalidArgument)
			require.NoError(t, s.Close())

			writeStoredSession(t, dir, name, invalid)
			_, err = backend.Open(dir, metastore.Config{Backend: name}, false)
			require.ErrorContains(t, err, "archived is unsupported")
		})
	}
}

func TestStartupCorrectsUnfamiliarStoredSessionState(t *testing.T) {
	for _, name := range []string{"sqlite", "file"} {
		t.Run(name, func(t *testing.T) {
			s, dir := open(t, name)
			created, err := s.CreateSession(session("default", "saved", "native"))
			require.NoError(t, err)
			created.Spec.Archived = true
			created, err = s.UpdateSession(created)
			require.NoError(t, err)
			require.NoError(t, s.Close())

			prior := created
			prior.Status.State = "future_state"
			writeStoredSession(t, dir, name, prior)

			config := metastore.Config{Backend: name}
			instance, err := massd.Start(t.Context(), massd.Options{
				ExplicitRuntimesOnly: true,
				DataDir:              dir,
				MetaStore:            config,
				Transport:            transport.Options{WriteTimeout: massd.DefaultWriteTimeout},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, instance.Shutdown(context.Background())) })
			require.NoError(t, instance.Shutdown(t.Context()))

			reopened, err := backend.Open(dir, config, true)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			saved, err := reopened.GetSession(resource.SessionRef{SessionID: created.Status.SessionID})
			require.NoError(t, err)
			require.Equal(t, events.Unknown, saved.Status.State)
			require.Equal(t, "state_unconfirmed_after_restart", saved.Status.Reason)
			require.True(t, saved.Spec.Archived)
			require.Equal(t, created.Spec, saved.Spec)
			require.Equal(t, created.Metadata.UID, saved.Metadata.UID)
			require.Equal(t, created.Metadata.Generation, saved.Metadata.Generation)
			require.NotEqual(t, created.Metadata.ResourceVersion, saved.Metadata.ResourceVersion)
		})
	}
}

func TestLegacyArchiveProjection(t *testing.T) {
	for _, name := range []string{"sqlite", "file"} {
		t.Run(name, func(t *testing.T) {
			s, dir := open(t, name)
			input := session("default", "saved", "native")
			input.Spec.Archived = true
			created, err := s.CreateSession(input)
			require.NoError(t, err)
			require.NoError(t, s.Close())

			payload, err := json.Marshal(map[string]any{
				"metadata": created.Metadata,
				"spec":     map[string]string{"runtimeRef": created.Spec.RuntimeRef, "cwd": created.Spec.Cwd},
				"status":   created.Status,
				"archived": true,
			})
			require.NoError(t, err)
			writeSessionPayload(t, dir, name, created, payload)

			reopened, err := backend.Open(dir, metastore.Config{Backend: name}, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			found, err := reopened.GetSession(resource.SessionRef{SessionID: testSessionID("native")})
			require.NoError(t, err)
			require.Equal(t, created, found)
			page, err := reopened.ListSessions(resource.SessionQuery{Archive: resource.SessionArchiveOnly})
			require.NoError(t, err)
			require.Equal(t, []resource.Session{created}, page.Items)
			found.Spec.Archived = false
			saved, err := reopened.UpdateSession(found)
			require.NoError(t, err)
			require.False(t, saved.Spec.Archived)
			require.Equal(t, created.Metadata.Generation, saved.Metadata.Generation)
			require.NotEqual(t, created.Metadata.ResourceVersion, saved.Metadata.ResourceVersion)
		})
	}
}

func TestMetaStoreLastWorkStateContract(t *testing.T) {
	invalidStates := []events.SessionState{events.Idle, "offline", "opening", "closing", events.Unknown, "archived", "bogus"}
	for _, name := range []string{"sqlite", "file"} {
		t.Run(name, func(t *testing.T) {
			config := metastore.Config{Backend: name}
			s, dir := open(t, name)

			for i, invalid := range invalidStates {
				forged := session("default", fmt.Sprintf("bad-%d", i), fmt.Sprintf("bad-%d", i))
				forged.Status.LastWorkState = invalid
				_, err := s.CreateSession(forged)
				require.ErrorIs(t, err, runtime.ErrInvalidArgument, "create state=%q", invalid)
			}

			input := session("default", "tracked", "tracked-id")
			input.Status.LastWorkState = events.Running
			created, err := s.CreateSession(input)
			require.NoError(t, err)
			require.Equal(t, events.Running, created.Status.LastWorkState)

			for _, invalid := range invalidStates {
				bad := created
				bad.Status.LastWorkState = invalid
				_, err = s.UpdateSession(bad)
				require.ErrorIs(t, err, runtime.ErrInvalidArgument, "update state=%q", invalid)
			}
			unchanged, err := s.GetSession(resource.SessionRef{SessionID: created.Status.SessionID})
			require.NoError(t, err)
			require.Equal(t, created, unchanged)

			rawStatus := readStoredSessionStatus(t, dir, name, created)
			require.JSONEq(t, `"running"`, string(rawStatus["lastWorkState"]))

			next := created
			next.Status.LastWorkState = events.RequiresAction
			updated, err := s.UpdateSession(next)
			require.NoError(t, err)
			require.Equal(t, events.RequiresAction, updated.Status.LastWorkState)
			require.Equal(t, created.Metadata.Generation, updated.Metadata.Generation)
			require.NotEqual(t, created.Metadata.ResourceVersion, updated.Metadata.ResourceVersion)
			require.NoError(t, s.Close())

			for _, readOnly := range []bool{true, false} {
				reopened, err := backend.Open(dir, config, readOnly)
				require.NoError(t, err)
				got, err := reopened.GetSession(resource.SessionRef{SessionID: created.Status.SessionID})
				require.NoError(t, err)
				require.Equal(t, events.RequiresAction, got.Status.LastWorkState)
				page, err := reopened.ListSessions(resource.SessionQuery{Namespace: "default"})
				require.NoError(t, err)
				require.Equal(t, []resource.Session{got}, page.Items)
				require.NoError(t, reopened.Close())
			}

			s, err = backend.Open(dir, config, false)
			require.NoError(t, err)
			clearedInput := updated
			clearedInput.Status.LastWorkState = ""
			cleared, err := s.UpdateSession(clearedInput)
			require.NoError(t, err)
			require.Empty(t, cleared.Status.LastWorkState)
			require.Equal(t, updated.Metadata.Generation, cleared.Metadata.Generation)
			require.NotEqual(t, updated.Metadata.ResourceVersion, cleared.Metadata.ResourceVersion)
			rawStatus = readStoredSessionStatus(t, dir, name, cleared)
			_, present := rawStatus["lastWorkState"]
			require.False(t, present, "empty lastWorkState must be omitted from stored JSON")
			require.NoError(t, s.Close())

			legacyPayload, err := json.Marshal(map[string]any{
				"metadata": cleared.Metadata,
				"spec":     cleared.Spec,
				"status": map[string]any{
					"sessionId": cleared.Status.SessionID,
					"nativeId":  cleared.Status.NativeID,
					"state":     cleared.Status.State,
				},
			})
			require.NoError(t, err)
			writeSessionPayload(t, dir, name, cleared, legacyPayload)

			for _, readOnly := range []bool{true, false} {
				reopened, err := backend.Open(dir, config, readOnly)
				require.NoError(t, err)
				legacy, err := reopened.GetSession(resource.SessionRef{SessionID: cleared.Status.SessionID})
				require.NoError(t, err)
				require.Empty(t, legacy.Status.LastWorkState)
				encoded, err := json.Marshal(legacy.Status)
				require.NoError(t, err)
				require.NotContains(t, string(encoded), "lastWorkState")
				if !readOnly {
					legacy.Status.LastWorkState = events.Running
					migrated, err := reopened.UpdateSession(legacy)
					require.NoError(t, err)
					require.Equal(t, events.Running, migrated.Status.LastWorkState)
					cleared = migrated
				}
				require.NoError(t, reopened.Close())
			}

			corrupted := cleared
			corrupted.Status.LastWorkState = events.Idle
			writeStoredSession(t, dir, name, corrupted)
			for _, readOnly := range []bool{true, false} {
				_, err := backend.Open(dir, config, readOnly)
				require.ErrorContains(t, err, "invalid stored Session lastWorkState")
				require.ErrorIs(t, err, runtime.ErrInvalidArgument)
			}
		})
	}
}

func readStoredSessionStatus(t *testing.T, dir, backendName string, session resource.Session) map[string]json.RawMessage {
	t.Helper()
	var payload []byte
	switch backendName {
	case "sqlite":
		db, err := sql.Open("sqlite", filepath.Join(dir, "metadata-authority.sqlite"))
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT payload FROM session WHERE uid=?", session.Status.SessionID).Scan(&payload))
	case "file":
		var err error
		payload, err = os.ReadFile(filepath.Join(dir, "sessions", session.Metadata.Namespace, session.Metadata.Name, "state.json"))
		require.NoError(t, err)
	default:
		t.Fatalf("unknown backend %q", backendName)
	}
	var envelope struct {
		Status map[string]json.RawMessage `json:"status"`
	}
	require.NoError(t, json.Unmarshal(payload, &envelope))
	return envelope.Status
}

func writeStoredSession(t *testing.T, dir, backendName string, session resource.Session) {
	t.Helper()
	payload, err := json.Marshal(session)
	require.NoError(t, err)
	writeSessionPayload(t, dir, backendName, session, payload)
}

func writeSessionPayload(t *testing.T, dir, backendName string, session resource.Session, payload []byte) {
	t.Helper()
	switch backendName {
	case "sqlite":
		db, err := sql.Open("sqlite", filepath.Join(dir, "metadata-authority.sqlite"))
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		result, err := db.ExecContext(t.Context(), "UPDATE session SET state=?, payload=? WHERE uid=?", string(session.Status.State), payload, session.Status.SessionID)
		require.NoError(t, err)
		count, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
	case "file":
		path := filepath.Join(dir, "sessions", session.Metadata.Namespace, session.Metadata.Name, "state.json")
		require.NoError(t, os.WriteFile(path, payload, 0o600))
	default:
		t.Fatalf("unknown backend %q", backendName)
	}
}
