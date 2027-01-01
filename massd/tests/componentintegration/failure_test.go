package componentintegration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type failureSuite struct {
	suite.Suite
	st   *massdtest.FileStores
	meta metastore.MetaStore
	svc  *service.Service
	reg  *runtime.Registry
	work string
}

func TestFailureSuite(t *testing.T) { suite.Run(t, new(failureSuite)) }

func (s *failureSuite) SetupTest() {
	dir := s.T().TempDir()
	var err error
	s.st, err = massdtest.OpenFileStores(dir, false)
	s.Require().NoError(err)
	s.reg = runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": codex.Factory{}, "claude": claude.Factory{}})
	s.meta = s.st.Meta
	s.svc = nil
}

func (s *failureSuite) TearDownTest() {
	if s.svc != nil {
		s.Require().NoError(s.svc.Shutdown(fixture.Context(s.T())))
	}
	s.Require().NoError(s.st.Close())
}

func (s *failureSuite) start(kind, name string, history service.EventStore) {
	path, work := fixture.NativeScenario(s.T(), kind, name)
	if kind == "codex" {
		catchUp := fixture.CodexNoCatchUp
		if name == "late-answer" {
			catchUp = fixture.CodexMissingInitialPage
		}
		path = fixture.ExpectCodexUserAttempts(s.T(), path, catchUp, nil)
	}
	s.work = work
	s.svc = service.NewWithOptions(
		s.meta, history, s.reg,
		service.Options{
			SessionIdleTimeout: service.DefaultSessionIdleTimeout,
			InteractionPolicy:  approveFixtureToolCall,
		},
	)
	bin := mock
	if kind == "claude" {
		bin = claudeMock
	}
	_, err := s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}})
	s.Require().NoError(err)
	_, err = s.svc.StartRuntime(fixture.Context(s.T()), "agent")
	s.Require().NoError(err)
}

func (s *failureSuite) spec(name string) resource.Session {
	return resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: name}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: s.work}}}
}

func (s *failureSuite) open(name string) resource.SessionRef {
	r, err := s.svc.CreateSession(fixture.Context(s.T()), s.spec(name))
	s.Require().NoError(err)
	return resource.SessionRef{SessionID: r.Status.SessionID}
}

func (s *failureSuite) input(ref resource.SessionRef) runtime.InputReceipt {
	r, err := s.svc.SendPrompt(fixture.Context(s.T()), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	s.Require().NoError(err)
	return r
}

func (s *failureSuite) until(sub *service.Subscription, state events.SessionState) string {
	var lastPersistentID string
	for {
		e, err := nextSubscription(sub, fixture.Context(s.T()))
		s.Require().NoError(err)
		if e.Persistent() {
			lastPersistentID = e.EventID
		}
		if p, ok := e.Payload().(events.StateUpdate); ok && p.State == state {
			return lastPersistentID
		}
	}
}

func (s *failureSuite) cancel(kind string) {
	s.start(kind, "cancel", s.st.Events)
	ref := s.open("demo")
	sub, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer sub.Close()
	receipt := s.input(ref)
	s.Equal(runtime.Bool(true), receipt.Acceptance.Sent)
	s.until(sub, events.Running)
	ack, err := s.svc.Cancel(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	s.Equal("controlAcknowledged", ack.Result)
	current, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(events.Running, current.Status.State)
	s.until(sub, events.Idle)
	if kind == "claude" {
		settled, err := s.svc.Cancel(fixture.Context(s.T()), ref)
		s.Require().NoError(err)
		s.Equal("noActiveWork", settled.Result)
	}
	_, err = s.svc.CloseSession(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	s.T().Log("PASS matched interrupt receipt acknowledges control; only native completion settles running work")
}

func (s *failureSuite) TestCodexCancelReceipt() { s.cancel("codex") }

func (s *failureSuite) TestClaudeCancelReceipt() { s.cancel("claude") }

func requireReleasedAfterExit(t *testing.T, svc *service.Service, ref resource.SessionRef, runtimeName, runtimeState string) {
	t.Helper()
	require.Eventually(t, func() bool {
		session, err := svc.GetSession(ref)
		if err != nil || session.Status.State != "offline" || session.Status.Reason != resource.SessionReasonOwnerReleased {
			return false
		}
		instance, err := svc.GetRuntime(runtimeName)
		return err == nil && instance.Status.State == runtimeState
	}, 10*time.Second, 10*time.Millisecond)
}

func (s *failureSuite) disconnect(kind string) {
	s.start(kind, "disconnect", s.st.Events)
	ref := s.open("demo")
	sub, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer sub.Close()
	receipt := s.input(ref)
	s.until(sub, events.Running)
	state := "running"
	if kind == "codex" {
		state = "stopped"
	}
	requireReleasedAfterExit(s.T(), s.svc, ref, "agent", state)
	s.Equal(runtime.Bool(true), receipt.Acceptance.Sent)
	if kind == "codex" {
		s.Equal(runtime.Bool(true), receipt.Acceptance.NativeAccepted)
	}
	_, err = s.svc.SendPrompt(fixture.Context(s.T()), ref, runtime.Input{Content: []events.ContentBlock{events.Text("must not resend")}})
	var rejected *runtime.OperationError
	s.Require().ErrorAs(err, &rejected)
	s.Equal("session_resume_required", rejected.Reason)
}

func (s *failureSuite) TestCodexDisconnect() { s.disconnect("codex") }

func (s *failureSuite) TestClaudeDisconnect() { s.disconnect("claude") }

func (s *failureSuite) TestUnknownInputIsNotResent() {
	s.start("codex", "unknown-input", s.st.Events)
	ref := s.open("demo")
	_, err := s.svc.SendPrompt(fixture.Context(s.T()), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	s.Require().ErrorContains(err, "outcome_unknown")
	requireReleasedAfterExit(s.T(), s.svc, ref, "agent", "stopped")
	_, err = s.svc.SendPrompt(fixture.Context(s.T()), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	s.Require().Error(err)
}

// The fault injects a successful authoritative file append followed by an unknown
// return. It does not synthesize Agent observations or replace the SDK Driver.
type unknownAppend struct {
	service.EventStore
	once     sync.Once
	entered  chan struct{}
	appended []events.SessionEvent
}

func (g *unknownAppend) Append(id string, records []events.SessionEvent) (*string, error) {
	fail := false
	if len(records) != 0 && !records[0].Private() && records[0].Type() != events.DialogueUserType {
		g.once.Do(func() { fail = true })
	}
	result, err := g.EventStore.Append(id, records)
	if fail && err == nil {
		g.appended = append(g.appended, records...)
		close(g.entered)
		return result, errors.New("injected outcome_unknown after durable append")
	}
	return result, err
}

func (s *failureSuite) TestUnknownAppendExplicitSettlement() {
	fault := &unknownAppend{EventStore: s.st.Events, entered: make(chan struct{})}
	s.start("codex", "basic", fault)
	ref := s.open("demo")
	sub, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer sub.Close()
	s.input(ref)
	select {
	case <-fault.entered:
	case <-fixture.Context(s.T()).Done():
		s.FailNow("missing append fault")
	}
	// No uncommitted fact is published; the healthy realtime stream remains open.
	wait, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	for {
		_, err := nextSubscription(sub, wait)
		if err != nil {
			s.Require().ErrorIs(err, context.DeadlineExceeded)
			break
		}
	}
	s.Require().NoError(sub.Err())
	query := store.HistoryQuery{Types: []string{"agent.message", "agent.thinking", "agent.tool_call", "agent.tool_result"}}
	var page store.HistoryPage
	s.Require().Eventually(func() bool {
		page, err = s.st.Events.ListHistory(ref.SessionID, query)
		return err == nil && len(page.Events) == len(fault.appended)
	}, time.Second, 5*time.Millisecond)
	for index, event := range fault.appended {
		s.Equal(event.EventID, page.Events[index].EventID)
	}
	s.Require().Eventually(func() bool { return s.svc.ReconcileHistory(fixture.Context(s.T()), ref) == nil }, time.Second, 5*time.Millisecond)
	s.Require().Eventually(func() bool {
		p, e := s.st.Events.ListHistory(ref.SessionID, query)
		return e == nil && len(p.Events) == 3
	}, time.Second, 5*time.Millisecond)
	page, err = s.st.Events.ListHistory(ref.SessionID, query)
	s.Require().NoError(err)
	for index, event := range fault.appended {
		s.Equal(event.EventID, page.Events[index].EventID)
	}
	_, err = s.svc.SendPrompt(fixture.Context(s.T()), ref, runtime.Input{Content: []events.ContentBlock{events.Text("sealed")}})
	s.Require().Error(err)
	s.T().Log("PASS written-but-unknown event not published; explicit full-prefix validation and same UUID settlement; admission stays sealed")
}

type slowAppend struct {
	service.EventStore
	once             sync.Once
	entered, release chan struct{}
	sessionName      string
}

func (g *slowAppend) Append(id string, records []events.SessionEvent) (*string, error) {
	if len(records) != 0 && records[0].SessionName == g.sessionName && !records[0].Private() {
		g.once.Do(func() { close(g.entered); <-g.release })
	}
	return g.EventStore.Append(id, records)
}

func (s *failureSuite) TestSlowStorageDoesNotBlockOtherSession() {
	gate := &slowAppend{EventStore: s.st.Events, sessionName: "a", entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	defer release()
	s.start("codex", "slow-isolation", gate)
	a := s.open("a")
	b := s.open("b")
	s.input(a)
	select {
	case <-gate.entered:
	case <-fixture.Context(s.T()).Done():
		s.FailNow("A storage gate")
	}
	sub, err := s.svc.SubscribeEvents(b)
	s.Require().NoError(err)
	defer sub.Close()
	s.input(b)
	s.until(sub, events.Running)
	finalID := s.until(sub, events.Idle)
	page := fixture.AwaitHistory(s.T(), finalID, func(page *store.HistoryPage) error {
		result, err := s.st.Events.ListHistory(b.SessionID, store.HistoryQuery{})
		*page = result
		return err
	})
	s.Require().Len(page.Events, 4)
	s.Equal(finalID, page.Events[3].EventID)
	blocked, err := s.st.Events.ListHistory(a.SessionID, store.HistoryQuery{})
	s.Require().NoError(err)
	s.Require().Empty(blocked.Events)
	release()
	_, err = s.svc.CloseSession(fixture.Context(s.T()), a)
	s.Require().NoError(err)
	_, err = s.svc.CloseSession(fixture.Context(s.T()), b)
	s.Require().NoError(err)
	s.T().Log("PASS B completes and persists while A append remains blocked in its own lane")
}

func (s *failureSuite) TestLateCreateKeepsOriginalReservation() {
	s.start("codex", "late-create", s.st.Events)
	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := s.svc.CreateSession(short, s.spec("a"))
	s.Require().ErrorContains(err, "outcome_unknown")
	_, err = s.svc.CreateSession(fixture.Context(s.T()), s.spec("a"))
	s.Require().ErrorIs(err, store.ErrConflict)
	b := s.open("b")
	_, err = s.svc.GetSession(b)
	s.Require().NoError(err)
	// Stop seals admission, waits original A settlement/cleanup, then releases B.
	_, err = s.svc.StopRuntime(fixture.Context(s.T()), "agent")
	s.Require().NoError(err)
	_, err = s.svc.GetSession(resource.SessionRef{Namespace: "default", Name: "a"})
	s.Require().ErrorIs(err, store.ErrNotFound)
	s.T().Log("PASS slow A does not block B; late A ID released under original owner before stop")
}

func (s *failureSuite) TestOldWorkCannotControlNewWork() {
	s.start("codex", "old-work", s.st.Events)
	ref := s.open("demo")
	sub, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer sub.Close()
	s.input(ref)
	s.until(sub, events.Running)
	s.until(sub, events.Idle)
	receipt := s.input(ref)
	s.Equal("turn-2", receipt.Submission)
	s.until(sub, events.Running)
	// The strict script puts turn-1 started/completed before turn-2 interrupt.
	time.Sleep(200 * time.Millisecond)
	ack, err := s.svc.Cancel(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	s.Equal("controlAcknowledged", ack.Result)
	current, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(events.Running, current.Status.State)
	s.until(sub, events.Idle)
}

func (s *failureSuite) TestBoundedOverloadRetainsDelivery() {
	gate := &slowAppend{EventStore: s.st.Events, sessionName: "demo", entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	defer release()
	s.start("codex", "overload", gate)
	ref := s.open("demo")
	s.input(ref)
	select {
	case <-gate.entered:
	case <-fixture.Context(s.T()).Done():
		s.FailNow("storage gate")
	}
	// Active-session overflow must start owned close, not stop the Runtime reader.
	s.Require().Eventually(func() bool {
		current, err := s.svc.GetSession(ref)
		return err == nil && current.Status.State == "closing"
	}, 2*time.Second, 5*time.Millisecond)
	_, err := s.svc.SendPrompt(fixture.Context(s.T()), ref, runtime.Input{Content: []events.ContentBlock{events.Text("sealed")}})
	requireOverloadOrResumeRequired(s.T(), err)
	release()
	// All original facts remain queryable after the storage gate is released.
	deadline := time.Now().Add(20 * time.Second)
	var history store.HistoryPage
	var historyErr error
	for time.Now().Before(deadline) {
		history, historyErr = s.st.Events.ListHistory(ref.SessionID, store.HistoryQuery{Limit: 1000})
		if !errors.Is(historyErr, store.ErrReplicaNotReady) {
			s.Require().NoError(historyErr)
			if len(history.Events) >= 160 {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	s.Require().NoError(historyErr)
	s.Require().Len(history.Events, 160)
	s.T().Log("PASS native Codex overload fails locally, owns close, and settles all 160 original facts without reader reconciliation")
}

// Each native turn fits in the Service delivery queue. Await its live idle
// event before starting the next turn so only the unread subscriber overflows.
func (s *failureSuite) publishSlowSubscriberTurns(ref resource.SessionRef) []events.SessionEvent {
	s.T().Helper()
	live, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer live.Close()
	ctx := fixture.Context(s.T())
	var facts []events.SessionEvent
	for range 2 {
		s.input(ref)
		running := false
		for {
			event, err := nextSubscription(live, ctx)
			s.Require().NoError(err)
			if event.Persistent() {
				facts = append(facts, event.WithoutNative())
			}
			if state, ok := event.Payload().(events.StateUpdate); ok && state.State != events.Unknown {
				running = running || state.State == events.Running
				if running && state.State == events.Idle {
					break
				}
			}
		}
	}
	s.Require().Len(facts, 140)
	return facts
}

func (s *failureSuite) requireSlowSubscriberHistory(ref resource.SessionRef, facts []events.SessionEvent) {
	s.T().Helper()
	page := fixture.AwaitHistory(s.T(), facts[len(facts)-1].EventID, func(page *store.HistoryPage) error {
		var err error
		*page, err = s.svc.ListHistoryEvents(ref, store.HistoryQuery{Limit: 1000})
		return err
	})
	s.Require().Equal(facts, page.Events)
	s.Require().Empty(page.Next)
}

func (s *failureSuite) TestSlowSubscriberDoesNotChangeHistory() {
	s.start("codex", "slow-subscriber", s.st.Events)
	ref := s.open("demo")
	sub, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer sub.Close()
	facts := s.publishSlowSubscriberTurns(ref)
	s.requireSlowSubscriberHistory(ref, facts)

	for range 128 {
		_, err = nextSubscription(sub, fixture.Context(s.T()))
		s.Require().NoError(err)
	}
	_, err = nextSubscription(sub, fixture.Context(s.T()))
	s.Require().ErrorIs(err, events.ErrSlowSubscriber)
}

type closingSessionGate struct {
	metastore.MetaStore
	once             sync.Once
	entered, release chan struct{}
}

func (gate *closingSessionGate) UpdateSession(session resource.Session) (resource.Session, error) {
	current, err := gate.MetaStore.UpdateSession(session)
	if err == nil && current.Status.State == "closing" {
		gate.once.Do(func() { close(gate.entered); <-gate.release })
	}
	return current, err
}

func (s *failureSuite) TestStopTimeoutSealsAdmissionUntilRelease() {
	gate := &closingSessionGate{MetaStore: s.meta, entered: make(chan struct{}), release: make(chan struct{})}
	s.meta = gate
	release := sync.OnceFunc(func() { close(gate.release) })
	defer release()
	s.start("codex", "stop-permission", s.st.Events)
	ref := s.open("demo")
	sub, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer sub.Close()
	s.input(ref)
	handle := ""
	for handle == "" {
		e, err := nextSubscription(sub, fixture.Context(s.T()))
		s.Require().NoError(err)
		if p, ok := e.Payload().(events.InteractionRequested); ok {
			handle = string(p.Interaction)
		}
	}
	owner := fixture.Context(s.T())
	timeout := func() {
		short, cancel := context.WithTimeout(owner, 100*time.Millisecond)
		defer cancel()
		_, err := s.svc.StopRuntime(short, "agent")
		var operation *runtime.OperationError
		s.Require().ErrorAs(err, &operation)
		s.Equal("runtime_stop_wait_abandoned", operation.Reason)
		s.ErrorIs(short.Err(), context.DeadlineExceeded)
	}
	timeout()
	select {
	case <-gate.entered:
	case <-owner.Done():
		s.T().Fatal("original stop did not reach the closing commit")
	}
	timeout()
	r, err := s.svc.GetRuntime("agent")
	s.Require().NoError(err)
	s.Equal("stopping", r.Status.State)
	_, err = s.svc.CreateSession(fixture.Context(s.T()), s.spec("other"))
	s.Require().Error(err)
	_, err = s.svc.SendPrompt(fixture.Context(s.T()), ref, runtime.Input{Content: []events.ContentBlock{events.Text("sealed")}})
	s.Require().Error(err)
	_, err = s.svc.ResumeSession(fixture.Context(s.T()), ref)
	s.Require().Error(err)
	_, err = s.svc.AnswerInteraction(fixture.Context(s.T()), ref, handle, map[string]any{"action": "accept", "content": map[string]any{"answers": map[string]any{"Which format?": "json"}}})
	s.Require().Error(err)
	release()
	s.Require().Eventually(func() bool {
		session, err := s.svc.GetSession(ref)
		return err == nil && session.Status.State == "offline"
	}, 2*time.Second, 5*time.Millisecond, "original stop owner continues after caller timeout")
	_, err = s.svc.StopRuntime(fixture.Context(s.T()), "agent")
	s.Require().NoError(err)
	s.T().Log("PASS stop timeout preserves stopping/closing and closed admission; late idle does not reopen; original release continues after caller timeout")
}

func (s *failureSuite) TestEarlyFactsWaitForIdentityCommit() {
	gate := &identityGate{MetaStore: s.st.Meta, entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	defer release()
	s.meta = gate
	s.start("claude", "early", s.st.Events)
	done := make(chan struct {
		session resource.Session
		err     error
	}, 1)
	go func() {
		session, err := s.svc.CreateSession(fixture.Context(s.T()), s.spec("demo"))
		done <- struct {
			session resource.Session
			err     error
		}{session, err}
	}()
	select {
	case <-gate.entered:
	case <-fixture.Context(s.T()).Done():
		s.FailNow("identity gate")
	}
	_, err := s.st.Meta.GetSession(resource.SessionRef{Namespace: "default", Name: "demo"})
	s.Require().ErrorIs(err, store.ErrNotFound)
	release()
	created := <-done
	s.Require().NoError(created.err)
	sessionID := created.session.Status.SessionID
	s.Require().Eventually(func() bool {
		p, e := s.st.Events.ListHistory(sessionID, store.HistoryQuery{})
		return e == nil && len(p.Events) == 3
	}, time.Second, 5*time.Millisecond)
	s.T().Log("PASS SDK-native pre-init complete facts stay bounded and invisible until persistent identity commit")
}

func (s *failureSuite) TestClaudeResumeDrainsEarlyFactsWithoutInput() {
	const frameCount = 129
	path, work := fixture.NativeScenario(s.T(), "claude", "early")
	s.work = work
	config := s.T().TempDir()
	closedPath := filepath.Join(s.T().TempDir(), "peer-closed")
	bin := filepath.Join(s.T().TempDir(), "claude-linked-replay")
	linkFixture(s.T(), bin, "claude-linked-replay")
	s.svc = service.NewWithOptions(
		s.meta, s.st.Events, s.reg,
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	_, err := s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{
		"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled, "env": testpeer.RuntimeEnv(map[string]string{
			"CLAUDE_CONFIG_DIR": config, "CLAUDE_LINKED_REPLAY_CLOSED": closedPath,
		}),
	}}}})
	s.Require().NoError(err)
	_, err = s.svc.StartRuntime(fixture.Context(s.T()), "agent")
	s.Require().NoError(err)
	ref := s.open("demo")
	s.Require().Eventually(func() bool {
		page, err := s.st.Events.ListHistory(ref.SessionID, store.HistoryQuery{})
		return err == nil && len(page.Events) == 3
	}, time.Second, 5*time.Millisecond)
	_, err = s.svc.CloseSession(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	s.Require().NoError(os.Remove(closedPath))
	original, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Require().Equal(events.SessionState("offline"), original.Status.State)
	before, err := s.svc.ListHistoryEvents(ref, store.HistoryQuery{})
	s.Require().NoError(err)
	s.Require().Len(before.Events, 3)
	fixture.PrepareClaudeSavedSession(s.T(), config, work, original.Status.NativeID)
	data, err := os.ReadFile(path)
	s.Require().NoError(err)
	var scenario map[string]any
	s.Require().NoError(json.Unmarshal(data, &scenario))
	responseID := func(index int) string { return fmt.Sprintf("resume-early-%03d", index+1) }
	originalFrames := scenario["frames"].([]any)
	frames := make([]any, 0, len(originalFrames)+frameCount-1)
	for _, value := range originalFrames {
		frame := value.(map[string]any)
		wire := frame["data"].(map[string]any)
		if wire["type"] != "assistant" {
			frames = append(frames, frame)
			continue
		}
		for index := range frameCount {
			earlyFrame, earlyWire := maps.Clone(frame), maps.Clone(wire)
			message := maps.Clone(wire["message"].(map[string]any))
			message["id"] = responseID(index)
			earlyWire["message"] = message
			earlyFrame["data"] = earlyWire
			frames = append(frames, earlyFrame)
		}
	}
	s.Require().Len(frames, len(originalFrames)+frameCount-1)
	scenario["frames"] = frames
	fixture.EnsureReadyObservation(scenario, "claude")
	data, err = json.Marshal(scenario)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(path, data, 0o600))
	resumed, err := s.svc.ResumeSessionWithOptions(fixture.Context(s.T()), ref, resource.SessionResume{})
	s.Require().NoError(err)
	s.Equal(ref.SessionID, resumed.Status.SessionID)
	s.Equal(original.Metadata.UID, resumed.Metadata.UID)
	s.Nil(resumed.PromptReceipt)
	s.Nil(resumed.PromptError)

	_, err = s.svc.CloseSession(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	expectedCount := len(before.Events) + 3*frameCount
	start, end, err := s.st.Events.CommittedBounds(ref.SessionID, "")
	s.Require().NoError(err)
	s.Require().Zero(start)
	s.Require().EqualValues(expectedCount+3, end, "close must commit the retained exchange, every live fact, and the coverage gap")
	closed, err := os.ReadFile(closedPath)
	s.Require().NoError(err, "strict replay must finish on EOF without a user frame")
	var pid int
	var resumeID string
	_, err = fmt.Sscan(string(closed), &pid, &resumeID)
	s.Require().NoError(err)
	s.Require().Positive(pid)
	s.Equal(original.Status.NativeID, resumeID)
	s.Require().ErrorIs(syscall.Kill(pid, 0), syscall.ESRCH, "resumed native peer must be released by close")
	current, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(events.SessionState("offline"), current.Status.State)
	s.Equal(resource.SessionReasonOwnerReleased, current.Status.Reason)
	s.Equal(original.Metadata.UID, current.Metadata.UID)

	committed := make([]events.SessionEvent, 0, expectedCount)
	for position := start + 1; position <= end; position++ {
		event, err := s.st.Events.ReadCommitted(ref.SessionID, position)
		s.Require().NoError(err)
		committed = append(committed, event)
	}
	s.Equal(before.Events, committed[:len(before.Events)], "existing event UUIDs and facts must remain unchanged")
	seen := make(map[string]bool, len(committed))
	for _, event := range committed {
		s.Require().NotEmpty(event.EventID)
		s.Require().False(seen[event.EventID], "duplicate event %s", event.EventID)
		seen[event.EventID] = true
	}
	var restored []events.SessionEvent
	var gaps, recoveredUser, recoveredAssistant int
	for _, event := range committed[len(before.Events):] {
		if coverage, ok := event.Payload().(events.HistoryCoverage); ok {
			s.Equal("delivery_boundary_unverified", coverage.Reason)
			gaps++
		} else if event.ItemID == fixture.ScopedItemID(original.Status.NativeID, "retained::last:0") {
			s.Equal(events.Text("last retained"), event.Payload().(events.AgentMessage).Content[0])
			recoveredAssistant++
		} else if user, ok := event.Payload().(agent.DialogueUser); ok {
			s.Equal([]events.ContentBlock{events.Text("first retained")}, user.Content)
			recoveredUser++
		} else {
			restored = append(restored, event)
		}
	}
	s.Require().Equal(1, gaps)
	s.Require().Equal(1, recoveredUser)
	s.Require().Equal(1, recoveredAssistant)
	s.Require().Len(restored, 3*frameCount)
	for index, event := range restored {
		s.Equal(ref.SessionID, event.SessionID)
		s.Nil(event.Replay)
		s.Equal(responseID(index/3), decodeClaudeMeta(s.T(), event).ResponseID)
		s.Equal(fixture.ScopedItemID(original.Status.NativeID, fmt.Sprintf("%s:%d", responseID(index/3), 2*(index%3))), event.ItemID)
		switch index % 3 {
		case 0:
			thinking, ok := event.Payload().(events.AgentThinking)
			s.Require().True(ok)
			s.Equal([]events.ContentBlock{events.Text("reason one")}, thinking.Content)
		case 1, 2:
			message, ok := event.Payload().(events.AgentMessage)
			s.Require().True(ok)
			s.Equal([]events.ContentBlock{events.Text([]string{"complete answer", "second block"}[index%3-1])}, message.Content)
		}
	}

	tail := committed[len(committed)-1].EventID
	s.Require().Eventually(func() bool {
		synced, err := s.st.Events.GetSyncProgress(ref.SessionID)
		return err == nil && synced != nil && *synced == tail
	}, 5*time.Second, 5*time.Millisecond, "SQLite projection must reach the committed WAL tail %s", tail)
	page, err := s.svc.ListHistoryEvents(ref, store.HistoryQuery{Limit: len(committed)})
	s.Require().NoError(err)
	s.Equal(&tail, page.SyncedEventID)
	s.Equal(committed, page.Events, "projected history must match the full ordered WAL")
	s.Empty(page.Next)
}

func (s *failureSuite) TestCancellationDuringIdentityCommitSettlesOriginalOwner() {
	gate := &identityGate{MetaStore: s.st.Meta, entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	defer release()
	s.meta = gate
	s.start("claude", "early", s.st.Events)
	caller, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.svc.CreateSession(caller, s.spec("demo")); done <- err }()
	// Start caller cancellation only after native open reached the identity
	// commit boundary; process startup time must not select a different scenario.
	select {
	case <-gate.entered:
	case <-fixture.Context(s.T()).Done():
		s.FailNow("native open did not reach identity commit")
	}
	cancel()
	s.Require().ErrorContains(<-done, "outcome_unknown")
	release()
	_, err := s.svc.StopRuntime(fixture.Context(s.T()), "agent")
	s.Require().NoError(err)
	r, err := s.svc.GetSession(resource.SessionRef{Namespace: "default", Name: "demo"})
	s.Require().NoError(err)
	s.Equal(events.SessionState("offline"), r.Status.State)
	s.Require().Eventually(func() bool {
		page, err := s.st.Events.ListHistory(r.Status.SessionID, store.HistoryQuery{})
		return err == nil && len(page.Events) == 3
	}, time.Second, 5*time.Millisecond)
}

func (s *failureSuite) TestLateAnswerCannotControlRecoveredRun() {
	s.start("codex", "late-answer", s.st.Events)
	ref := s.open("demo")
	sub, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer sub.Close()
	s.input(ref)
	old := ""
	for old == "" {
		e, err := nextSubscription(sub, fixture.Context(s.T()))
		s.Require().NoError(err)
		if p, ok := e.Payload().(events.InteractionRequested); ok {
			old = string(p.Interaction)
		}
	}
	s.until(sub, events.Idle)
	_, err = s.svc.CloseSession(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	_, err = s.svc.ResumeSession(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	_, err = s.svc.SendPrompt(fixture.Context(s.T()), ref, runtime.Input{Content: []events.ContentBlock{events.Text("continue")}})
	s.Require().NoError(err)
	s.until(sub, events.Running)
	_, err = s.svc.AnswerInteraction(fixture.Context(s.T()), ref, old, map[string]any{"action": "accept", "content": map[string]any{"answers": map[string]any{"format": map[string]any{"answers": []string{"json"}}}}})
	s.Require().Error(err)
	s.until(sub, events.Idle)
	s.T().Log("PASS native resolved original handle and old turn notifications cannot answer or terminate the recovered run")
}

type unknownIdentity struct {
	metastore.MetaStore
	id string
}

func (g *unknownIdentity) CreateSession(r resource.Session) (resource.Session, error) {
	value, err := g.MetaStore.CreateSession(r)
	if err != nil {
		return value, err
	}
	g.id = value.Status.SessionID
	return value, errors.New("injected unknown identity commit")
}

func (s *failureSuite) TestUnknownIdentityCommitReconcilesOriginalFacts() {
	identity := &unknownIdentity{MetaStore: s.st.Meta}
	s.meta = identity
	s.start("claude", "early", s.st.Events)
	_, err := s.svc.CreateSession(fixture.Context(s.T()), s.spec("demo"))
	s.Require().ErrorContains(err, "unknown identity commit")
	_, err = s.svc.CreateSession(fixture.Context(s.T()), s.spec("demo"))
	s.Require().ErrorIs(err, store.ErrConflict)
	page, err := s.st.Events.ListHistory(identity.id, store.HistoryQuery{})
	s.Require().NoError(err)
	s.Empty(page.Events)
	err = s.svc.ReconcileOpening(fixture.Context(s.T()), "agent", runtime.Address{Namespace: "default", SessionName: "demo"})
	s.Require().NoError(err)
	r, err := s.svc.GetSession(resource.SessionRef{Namespace: "default", Name: "demo"})
	s.Require().NoError(err)
	s.Equal(events.SessionState("offline"), r.Status.State)
	s.Require().Eventually(func() bool {
		page, err := s.st.Events.ListHistory(r.Status.SessionID, store.HistoryQuery{})
		return err == nil && len(page.Events) == 3
	}, time.Second, 5*time.Millisecond)
	s.T().Log("PASS unknown identity commit preserves reservation and early facts until explicit original-owner readback and release")
}

func (s *failureSuite) TestConcurrentStopSharesOriginalResponsibility() {
	s.start("codex", "stop-running", s.st.Events)
	ref := s.open("demo")
	sub, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer sub.Close()
	s.input(ref)
	s.until(sub, events.Running)
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := s.svc.StopRuntime(fixture.Context(s.T()), "agent"); done <- err }()
	}
	for range 2 {
		s.Require().NoError(<-done)
	}
	r, err := s.svc.GetRuntime("agent")
	s.Require().NoError(err)
	s.Equal("stopped", r.Status.State)
}

type overflowSubscriptionAPI struct {
	*service.Service

	broadcast  *events.EventBroadcast
	prePublish []events.SessionEvent
}

func (a *overflowSubscriptionAPI) SubscribeEvents(resource.SessionRef) (*service.Subscription, error) {
	subscription, err := a.broadcast.Subscribe()
	if err != nil {
		return nil, err
	}
	for _, event := range a.prePublish {
		if err := a.broadcast.Publish(event); err != nil {
			_ = subscription.Close()
			return nil, err
		}
	}
	return subscription, nil
}

type subscriptionOverflowFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Result  json.RawMessage `json:"result"`
	Params  json.RawMessage `json:"params"`
	Error   json.RawMessage `json:"error"`
}

func dialSubscriptionOverflow(t *testing.T, server *httptest.Server, ref resource.SessionRef) (*websocket.Conn, string) {
	t.Helper()
	conn, response, err := websocket.DefaultDialer.DialContext(fixture.Context(t), "ws"+strings.TrimPrefix(server.URL, "http")+"/jsonrpc", nil)
	if response != nil {
		_ = response.Body.Close()
	}
	requireNoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	requireNoError(t, conn.WriteJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      "init",
		"method":  "initialize",
		"params":  map[string]string{"protocolVersion": rpcwire.Version},
	}))
	readSubscriptionOverflowFrame(t, conn)
	requireNoError(t, conn.WriteJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      "subscribe",
		"method":  "session/subscribe",
		"params":  map[string]any{"sessionRef": fixture.RefV7(ref)},
	}))
	frame := readSubscriptionOverflowFrame(t, conn)
	var result struct {
		SubscriptionID string `json:"subscriptionId"`
	}
	requireNoError(t, json.Unmarshal(frame.Result, &result))
	if result.SubscriptionID == "" {
		t.Fatal("subscription response did not contain an ID")
	}
	return conn, result.SubscriptionID
}

func readSubscriptionOverflowFrame(t *testing.T, conn *websocket.Conn) subscriptionOverflowFrame {
	t.Helper()
	requireNoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	messageType, raw, err := conn.ReadMessage()
	requireNoError(t, err)
	if messageType != websocket.TextMessage {
		t.Fatalf("unexpected WebSocket message type %d", messageType)
	}
	var frame subscriptionOverflowFrame
	requireNoError(t, json.Unmarshal(raw, &frame))
	return frame
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (s *failureSuite) TestSubscriptionOverflowIsExplicit() {
	s.start("codex", "slow-subscriber", s.st.Events)
	ref := s.open("demo")
	facts := s.publishSlowSubscriberTurns(ref)
	s.requireSlowSubscriberHistory(ref, facts)

	session, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	history, err := s.svc.ListHistoryEvents(ref, store.HistoryQuery{Limit: 2})
	s.Require().NoError(err)
	s.Require().Len(history.Events, 2)
	broadcast, err := events.NewBroadcast(session.Metadata.Namespace, session.Metadata.Name, ref.SessionID, 1)
	s.Require().NoError(err)
	// This injects an already-overflowed EventBroadcast into the transport. The
	// real Service overflow path is covered by TestSlowSubscriberDoesNotChangeHistory.
	api := &overflowSubscriptionAPI{
		Service:    s.svc,
		broadcast:  broadcast,
		prePublish: history.Events,
	}
	handler, err := transport.New(api, transport.Options{WriteTimeout: 30 * time.Second})
	s.Require().NoError(err)
	defer handler.Shutdown()
	server := httptest.NewServer(handler)
	defer server.Close()
	conn, subscriptionID := dialSubscriptionOverflow(s.T(), server, resource.SessionRef{NativeID: session.Status.NativeID})

	first := readSubscriptionOverflowFrame(s.T(), conn)
	s.Equal("session/event", first.Method)
	var firstParams struct {
		SubscriptionID string                `json:"subscriptionId"`
		Event          rpcwire.ObservedEvent `json:"event"`
	}
	s.Require().NoError(json.Unmarshal(first.Params, &firstParams))
	s.Equal(subscriptionID, firstParams.SubscriptionID)
	s.Equal(history.Events[0].EventID, firstParams.Event.EventID)

	closed := readSubscriptionOverflowFrame(s.T(), conn)
	s.Equal("subscription/closed", closed.Method)
	var closedParams struct {
		SubscriptionID string                  `json:"subscriptionId"`
		Error          *runtime.OperationError `json:"error"`
	}
	s.Require().NoError(json.Unmarshal(closed.Params, &closedParams))
	s.Equal(subscriptionID, closedParams.SubscriptionID)
	s.Require().NotNil(closedParams.Error)
	s.Equal("resource_exhausted", closedParams.Error.Code)
	s.Equal("slow_subscriber", closedParams.Error.Reason)
	s.Equal("Observation capacity exceeded", closedParams.Error.Message)
	s.NotContains(closedParams.Error.Message, "slow subscriber")
	s.requireSlowSubscriberHistory(ref, facts)
	s.T().Log("PASS overflowed EventBroadcast maps to one historical event followed by explicit redacted subscription/closed; full 140-fact history preserved")
}
