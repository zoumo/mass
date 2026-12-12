package componentintegration_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
)

type LifecycleSuite struct{ suite.Suite }

type runtimeStatusGate struct {
	metastore.MetaStore
	once             sync.Once
	entered, release chan struct{}
}

func (g *runtimeStatusGate) UpdateRuntime(r resource.Runtime) (resource.Runtime, error) {
	if r.Status.State == "running" {
		g.once.Do(func() { close(g.entered); <-g.release })
	}
	return g.MetaStore.UpdateRuntime(r)
}

func (lifecycleSuite *LifecycleSuite) TestConcurrentDesiredSpecAndStartStatus() {
	t := lifecycleSuite.T()
	dir := t.TempDir()
	st, err := massdtest.OpenFileStores(dir, false)
	require.NoError(t, err)
	defer st.Close()
	gate := &runtimeStatusGate{MetaStore: st.Meta, entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	defer release()
	reg := runtime.NewRegistry(map[string]runtime.Factory{"codex": codex.Factory{RecoveryDir: filepath.Join(dir, "private")}})
	svc := service.NewWithOptions(gate, st.Events, reg, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
	t.Cleanup(func() { require.NoError(t, svc.Shutdown(fixture.Context(t))) })
	path, work := fixture.CodexScenario(t)
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": path}}}})
	require.NoError(t, err)
	started := make(chan error, 1)
	go func() { _, e := svc.StartRuntime(fixture.Context(t), "agent"); started <- e }()
	select {
	case <-gate.entered:
	case <-fixture.Context(t).Done():
		t.Fatal("start did not reach status write")
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, e := svc.UpdateRuntime("agent", resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": filepath.Join(dir, fmt.Sprintf("desired-%d.json", i))}}})
			if e != nil {
				t.Errorf("update failed: %v", e)
			}
		}(i)
	}
	wg.Wait()
	desired, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.EqualValues(t, 17, desired.Metadata.Generation)
	release()
	require.NoError(t, <-started)
	applied, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, desired.Spec, applied.Spec)
	require.EqualValues(t, 17, applied.Metadata.Generation)
	require.EqualValues(t, 1, applied.Status.AppliedGeneration)
	r, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}})
	require.NoError(t, err)
	require.EqualValues(t, 1, r.Status.RuntimeGeneration)
	finishInput(t, svc, resource.SessionRef{SessionID: r.Status.SessionID}, "hello")
	_, err = svc.StopRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	t.Log("PASS stale start-status CAS conflict preserves all 16 concurrent desired revisions; active Driver/session remain generation 1")
}

func lifecycleService(t *testing.T, dir string) (*service.Service, *massdtest.FileStores) {
	t.Helper()
	st, err := massdtest.OpenFileStores(dir, false)
	require.NoError(t, err)
	reg := runtime.NewRegistry(map[string]runtime.Factory{"codex": codex.Factory{RecoveryDir: filepath.Join(dir, "private")}, "claude": claude.Factory{RecoveryDir: filepath.Join(dir, "private")}})
	svc := service.NewWithOptions(
		st.Meta, st.Events, reg,
		service.Options{
			SessionIdleTimeout: service.DefaultSessionIdleTimeout,
			InteractionPolicy:  approveFixtureToolCall,
		},
	)
	t.Cleanup(func() { require.NoError(t, svc.Shutdown(fixture.Context(t))); require.NoError(t, st.Close()) })
	return svc, st
}

func finishInput(t *testing.T, svc *service.Service, ref resource.SessionRef, input string) string {
	t.Helper()
	sub, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	defer sub.Close()
	_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text(input)}})
	require.NoError(t, err)
	message := false
	var lastID string
	forwardingGaps := 0
	for {
		e, err := nextSubscription(sub, fixture.Context(t))
		require.NoError(t, err)
		if p, ok := e.Payload().(events.SessionError); ok {
			require.Equal(t, "native_relationship_gap", p.Reason)
			fixture.RequireClaudeForwardingGap(t, e)
			forwardingGaps++
		}
		if e.Type() == "agent.message" {
			message = true
		}
		if e.Persistent() {
			lastID = e.EventID
		}
		if p, ok := e.Payload().(events.StateUpdate); ok && p.State != nil && *p.State == events.Idle && message {
			break
		}
	}
	require.LessOrEqual(t, forwardingGaps, 1)
	return lastID
}

func (lifecycleSuite *LifecycleSuite) TestCodexConfigurationStopAndColdResume() {
	t := lifecycleSuite.T()
	dir := t.TempDir()
	gate := filepath.Join(t.TempDir(), "release-unsubscribe")
	svc, st := lifecycleService(t, dir)
	createPath, work := fixture.NativeScenario(t, "codex", "lifecycle-create")
	resumePath, _ := fixture.NativeScenario(t, "codex", "lifecycle-resume")
	// Both phases use the original workspace. Nothing is copied from personal data.
	resumePath = fixture.ReplaceWorkspace(t, resumePath, work)
	spec := resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{
		"executable": mock, "scenario": createPath,
		"env": testpeer.RuntimeEnv(map[string]string{"MASS_TESTPEER_UNSUBSCRIBE_GATE": gate}),
	}}}
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "unused"}, Spec: spec})
	require.NoError(t, err)
	require.NoError(t, svc.DeleteRuntime("unused"))
	_, err = svc.GetRuntime("unused")
	require.ErrorIs(t, err, store.ErrNotFound)
	r, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: spec})
	require.NoError(t, err)
	require.EqualValues(t, 1, r.Metadata.Generation)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { assert.NoError(t, os.WriteFile(gate, nil, 0o600)) }) }
	defer release()
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	// Service must reject deletion even without any Session references, without stopping.
	require.ErrorIs(t, svc.DeleteRuntime("agent"), runtime.ErrFailedPrecondition)
	running, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", running.Status.State)
	first, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "z", Name: "same"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: first.Status.SessionID}
	history := awaitServiceHistory(t, svc, ref, finishInput(t, svc, ref, "hello"))
	require.Len(t, history.Events, 4)
	// Desired type and config are mutable, even with live references.
	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": claudeMock, "scenario": resumePath}}})
	require.NoError(t, err)
	for _, endpoint := range []string{"unix:///tmp/unused.sock", "wss://example.invalid/agent"} {
		connected := resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": endpoint}}}
		desired, updateErr := svc.UpdateRuntime("agent", connected)
		require.NoError(t, updateErr)
		require.Equal(t, connected, desired.Spec)
		require.EqualValues(t, 1, desired.Status.AppliedGeneration)
	}
	spec.Config = runtime.Config{"launch": map[string]any{"executable": mock, "scenario": resumePath}}
	updated, err := svc.UpdateRuntime("agent", spec)
	require.NoError(t, err)
	require.EqualValues(t, 5, updated.Metadata.Generation)
	require.EqualValues(t, 1, updated.Status.AppliedGeneration)
	again, err := svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	require.Equal(t, updated, again)
	second, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "a", Name: "same"}, Spec: first.Spec})
	require.NoError(t, err)
	require.EqualValues(t, 1, second.Status.RuntimeGeneration, "new sessions still use old effective snapshot")
	require.Error(t, svc.DeleteRuntime("agent"))
	page, err := svc.ListSessions(resource.SessionQuery{Limit: 1})
	require.NoError(t, err)
	require.Equal(t, "a", page.Items[0].Metadata.Namespace)
	require.NotEmpty(t, page.Next)
	page2, err := svc.ListSessions(resource.SessionQuery{After: page.Next, Limit: 9})
	require.NoError(t, err)
	require.Equal(t, first.Status.SessionID, page2.Items[0].Status.SessionID)
	closeCtx := fixture.Context(t)
	closed := make(chan error, 1)
	go func() {
		_, e := svc.CloseSession(closeCtx, resource.SessionRef{Namespace: "z", Name: "same"})
		closed <- e
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(gate + ".ready")
		return err == nil
	}, 5*time.Second, time.Millisecond, "native peer must receive thread/unsubscribe before replying")
	closing, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), closing.Status.State)
	select {
	case e := <-closed:
		t.Fatalf("close preceded native release: %v", e)
	default:
	}
	release()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-closeCtx.Done():
		t.Fatalf("close did not settle after native release: %v", closeCtx.Err())
	}
	saved, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), saved.Status.State)
	require.Zero(t, saved.Status.AppliedGeneration)
	_, err = svc.StopRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	offline, err := svc.GetSession(resource.SessionRef{SessionID: second.Status.SessionID})
	require.NoError(t, err)
	require.Zero(t, offline.Status.RuntimeGeneration)
	require.Equal(t, events.SessionState("offline"), offline.Status.State)
	stopped, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "stopped", stopped.Status.State)
	require.Zero(t, stopped.Status.AppliedGeneration)
	// Reading/listing never activates a Driver.
	_, err = svc.ListRuntimes(resource.RuntimeQuery{})
	require.NoError(t, err)
	_, err = svc.ListSessions(resource.SessionQuery{})
	require.NoError(t, err)
	afterList, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, stopped, afterList)
	require.NoError(t, svc.Shutdown(fixture.Context(t)))
	require.NoError(t, st.Close())

	cold, st2 := lifecycleService(t, dir)
	r, err = cold.GetRuntime("agent")
	require.NoError(t, err)
	// Simulate deletion/recreation by another resource owner. Service deletion
	// correctly forbids this while persistent references exist; UID is not ownership.
	require.NoError(t, st2.Meta.DeleteRuntime("agent", r.Metadata.ResourceVersion))
	recreated, err := cold.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: r.Spec})
	require.NoError(t, err)
	require.NotEqual(t, r.Metadata.UID, recreated.Metadata.UID)
	r, err = cold.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	require.EqualValues(t, 1, r.Status.AppliedGeneration)
	// Missing material must fail without consuming the native resume frame.
	files, err := filepath.Glob(filepath.Join(dir, "private", "codex", "*", "*.json"))
	require.NoError(t, err)
	require.Len(t, files, 2)
	for _, p := range files {
		require.NoError(t, os.Rename(p, p+".saved"))
	}
	_, err = cold.ResumeSession(fixture.Context(t), ref)
	var missing *runtime.OperationError
	require.ErrorAs(t, err, &missing)
	require.Equal(t, "conflict", missing.Code)
	require.Equal(t, resource.SessionReasonRecoveryMissing, missing.Reason)
	recorded, err := cold.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, resource.SessionReasonRecoveryMissing, recorded.Status.Reason)
	for _, p := range files {
		require.NoError(t, os.Rename(p+".saved", p))
	}
	for _, p := range files {
		original, e := os.ReadFile(p)
		require.NoError(t, e)
		var m map[string]any
		require.NoError(t, json.Unmarshal(original, &m))
		if m["id"] != "codex-session" {
			continue
		}
		m["owner"] = "another-runtime"
		bad, e := json.Marshal(m)
		require.NoError(t, e)
		require.NoError(t, os.WriteFile(p, bad, 0o600))
		_, e = cold.ResumeSession(fixture.Context(t), ref)
		require.ErrorContains(t, e, "context mismatch")
		require.NoError(t, os.WriteFile(p, original, 0o600))
	}
	resumed, err := cold.ResumeSession(fixture.Context(t), resource.SessionRef{Namespace: "z", Name: "same"})
	require.NoError(t, err)
	require.Equal(t, first.Metadata.UID, resumed.Metadata.UID)
	require.Equal(t, first.Metadata.CreatedAt, resumed.Metadata.CreatedAt)
	require.Equal(t, first.Status.SessionID, resumed.Status.SessionID)
	require.Equal(t, first.Spec, resumed.Spec)
	_, err = cold.ResumeSession(fixture.Context(t), ref)
	require.Error(t, err, "no competing controller")
	before, err := cold.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Equal(t, history, before, "resume metadata is not new history")
	after := awaitServiceHistory(t, cold, ref, finishInput(t, cold, ref, "continue"))
	require.Len(t, after.Events, 8)
	require.Equal(t, history.Events, after.Events[:4])
	require.NotEqual(t, *history.SyncedEventID, *after.SyncedEventID)
	stopped, err = cold.StopRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	require.Equal(t, "stopped", stopped.Status.State)
	t.Log("PASS actual SDK/fake: desired type/config, old Driver, new-session snapshot, native release gate, stop, cold material validation, original ID/ownership/history, no replay")
}

func (lifecycleSuite *LifecycleSuite) TestClaudeStopAndColdResume() {
	t := lifecycleSuite.T()
	dir := t.TempDir()
	svc, st := lifecycleService(t, dir)
	path, work := fixture.NativeScenario(t, "claude", "basic")
	resumePath, _ := fixture.NativeScenario(t, "claude", "lifecycle-resume")
	fixture.ReplaceWorkspace(t, resumePath, work)
	const sessionID = "11111111-1111-4111-8111-111111111111"
	path = fixture.ReplaceClaudeScenarioSessionID(t, path, sessionID)
	resumePath = fixture.ReplaceClaudeScenarioSessionID(t, resumePath, sessionID)
	configDir := t.TempDir()
	// Use one executable across cold recovery; resumed frames echo the
	// dynamic caller UUID while preserving every retained baseline frame.
	bin := filepath.Join(t.TempDir(), "claude-linked-replay")
	linkFixture(t, bin, "claude-linked-replay")
	spec := resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled, "env": testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": configDir})}}}
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: spec})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	original, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "n", Name: "claude"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	fixture.PrepareClaudeSavedSession(t, configDir, work, ref.SessionID)
	history := awaitServiceHistory(t, svc, ref, finishInput(t, svc, ref, "hello"))
	require.NotEmpty(t, history.Events)
	spec.Config = runtime.Config{"launch": map[string]any{"executable": bin, "scenario": resumePath, "contextSampling": runtime.ContextSamplingDisabled, "env": testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": configDir})}}
	_, err = svc.UpdateRuntime("agent", spec)
	require.NoError(t, err)
	_, err = svc.StopRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	require.NoError(t, svc.Shutdown(fixture.Context(t)))
	require.NoError(t, st.Close())
	cold, _ := lifecycleService(t, dir)
	r, err := cold.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	require.EqualValues(t, 2, r.Status.AppliedGeneration)
	resumed, err := cold.ResumeSessionWithInput(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("continue")}})
	require.NoError(t, err)
	require.Equal(t, original.Status.SessionID, resumed.Status.SessionID)
	require.Equal(t, original.Metadata.UID, resumed.Metadata.UID)
	require.EqualValues(t, 2, resumed.Status.RuntimeGeneration)
	before, err := cold.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Equal(t, history, before)
	var after store.HistoryPage
	require.Eventually(t, func() bool {
		after, err = cold.ListHistoryEvents(ref, store.HistoryQuery{})
		if err != nil || len(after.Events) <= len(history.Events) {
			return false
		}
		current, e := cold.GetSession(ref)
		return e == nil && current.Status.State == events.Idle
	}, 5*time.Second, 10*time.Millisecond, "resume input must complete and settle")
	require.Greater(t, len(after.Events), len(history.Events))
	require.Equal(t, history.Events, after.Events[:len(history.Events)])
	_, err = cold.CloseSession(fixture.Context(t), ref)
	require.NoError(t, err)
	t.Log("PASS actual SDK/fake Claude ResumeID startup, observed init same ID/cwd, durable history prefix and separate new input; synthetic linked replay, not real native persistence")
}

func (lifecycleSuite *LifecycleSuite) TestCloseResumeKeepsObserversAndIdentity() {
	t := lifecycleSuite.T()
	svc, _ := lifecycleService(t, t.TempDir())
	path, work := fixture.NativeScenario(t, "codex", "close-resume")
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": path}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	r, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "n", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: r.Status.SessionID}
	finishInput(t, svc, ref, "hello")
	sub, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	defer sub.Close()
	_, err = svc.CloseSession(fixture.Context(t), ref)
	require.NoError(t, err)
	_, err = svc.ResumeSession(fixture.Context(t), ref)
	require.NoError(t, err)
	_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("continue")}})
	require.NoError(t, err)
	message := false
	for {
		e, err := nextSubscription(sub, fixture.Context(t))
		require.NoError(t, err)
		if p, ok := e.Payload().(events.AgentMessage); ok {
			require.Equal(t, events.Text("new answer"), p.Content[0])
			message = true
		}
		if p, ok := e.Payload().(events.StateUpdate); ok && p.State != nil && *p.State == events.Idle && message {
			break
		}
	}
	_, err = svc.CloseSession(fixture.Context(t), ref)
	require.NoError(t, err)
	t.Log("PASS original live subscriber survives close/resume and receives only subsequent live facts on the original persistent identity")
}

func TestLifecycleSuite(t *testing.T) { suite.Run(t, new(LifecycleSuite)) }
