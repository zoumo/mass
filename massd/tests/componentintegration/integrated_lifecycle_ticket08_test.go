package componentintegration_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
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

type ticket08Gate struct {
	service.EventStore
	item             string
	entered, release chan struct{}
	targetEventID    string // published via entered
	once             sync.Once
}

// Commit an admitted prefix before blocking the target record. Provider batches
// may differ; the public EventStore boundary defines the same fault point.
func (g *ticket08Gate) Append(id string, batch []events.SessionEvent) (*string, error) {
	var appendErr error
	for i, e := range batch {
		message, _ := e.Payload().(events.AgentMessage)
		if message.MessageID != g.item && (e.Replay == nil || e.Replay.NativeRecordID != g.item) {
			continue
		}
		g.once.Do(func() {
			if i > 0 {
				_, appendErr = g.EventStore.Append(id, batch[:i])
				if appendErr != nil {
					return
				}
				batch = batch[i:]
			}
			g.targetEventID = e.EventID
			close(g.entered)
			<-g.release
		})
		if appendErr != nil {
			return nil, appendErr
		}
		break
	}
	return g.EventStore.Append(id, batch)
}

type ticket08Factory struct {
	runtime.CoreFactory
	requests  chan events.InteractionRequested
	configure func(*ticket08Core)
}

func (f ticket08Factory) New(name string, c runtime.Config) (runtime.Core, error) {
	d, err := f.CoreFactory.New(name, c)
	if err != nil {
		return nil, err
	}
	wrapped := &ticket08Core{Core: d, requests: f.requests}
	if f.configure != nil {
		f.configure(wrapped)
	}
	return wrapped, nil
}

type ticket08Core struct {
	runtime.Core
	requests       chan events.InteractionRequested
	cancelEntered  chan struct{}
	cancelOnce     sync.Once
	loseCleanupAck bool
	injected       atomic.Bool
}

type ticket08Binding struct {
	runtime.Session
	owner *ticket08Core
}

func (session *ticket08Binding) CancelHistoryLoad(ctx context.Context) error {
	d := session.owner
	if d.cancelEntered != nil {
		d.cancelOnce.Do(func() { close(d.cancelEntered) })
	}
	err := session.Session.CancelHistoryLoad(ctx)
	if err == nil && d.loseCleanupAck {
		d.injected.Store(true)
		return runtime.Unavailable("injected cleanup acknowledgement lost")
	}
	return err
}

func (d *ticket08Core) NewSession(address runtime.Address) runtime.Session {
	return &ticket08Binding{d.Core.NewSession(address), d}
}

func (session *ticket08Binding) Events() events.Stream {
	d := session.owner
	stream := session.Session.Events()
	return ticket08Stream{stream, d.requests}
}

type ticket08Stream struct {
	events.Stream
	requests chan events.InteractionRequested
}

func (s ticket08Stream) Next(c context.Context) (events.StreamItem, error) {
	e, err := s.Stream.Next(c)
	if p, ok := e.Event.Payload().(events.InteractionRequested); ok {
		s.requests <- p
	}
	return e, err
}

func ticket08HTTP(t *testing.T, kind string, gate *ticket08Gate, configure ...func(*ticket08Core)) (*client.Client, chan events.InteractionRequested, string, *service.Service) {
	t.Helper()
	bin := fixtureBinary(t, "ticket08-lifecycle-peer")
	binary, err := os.ReadFile(bin)
	require.NoError(t, err)
	t.Logf("owned authored peer sha256=%x", sha256.Sum256(binary))
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	gate.EventStore = st.Events
	var native runtime.CoreFactory = codex.Factory{}
	if kind == "claude" {
		native = claude.Factory{}
	}
	requests := make(chan events.InteractionRequested, 8)
	var option func(*ticket08Core)
	if len(configure) > 0 {
		option = configure[0]
	}
	var owned *ticket08Core
	wrappedOption := func(d *ticket08Core) {
		owned = d
		if option != nil {
			option(d)
		}
	}
	svc := service.NewWithOptions(
		st.Meta, gate, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{kind: ticket08Factory{native, requests, wrappedOption}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	evidence := t.TempDir()
	config := t.TempDir()
	key := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(project, "-")
	dir := filepath.Join(config, "projects", key)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	f, err := os.Create(filepath.Join(dir, "11111111-1111-4111-8111-111111111111.jsonl"))
	require.NoError(t, err)
	for i, id := range []string{"saved-first", "saved-last"} {
		var parent any
		if i > 0 {
			parent = "saved-first"
		}
		require.NoError(t, json.NewEncoder(f).Encode(map[string]any{"type": "assistant", "uuid": id, "parentUuid": parent, "sessionId": "11111111-1111-4111-8111-111111111111", "cwd": project, "message": map[string]any{"id": id, "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "retained " + id}}}}))
	}
	require.NoError(t, f.Close())
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{"KIND": kind, "PROJECT": project, "EVIDENCE": evidence, "CLAUDE_CONFIG_DIR": config})}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	server := httptest.NewServer(h)
	c := fixture.NewRPCClient(t, server.URL, "")
	t.Cleanup(func() {
		server.Close()
		h.Shutdown()
		shutdownErr := svc.Shutdown(fixture.Context(t))
		if owned.loseCleanupAck {
			require.True(t, owned.injected.Load(), "native cleanup must have succeeded before its acknowledgement was lost")
			require.ErrorContains(t, shutdownErr, "injected cleanup acknowledgement lost", "the Service still owns unresolved cleanup")
			require.NoError(t, owned.Core.Stop(fixture.Context(t)), "explicit teardown releases underlying native resources; not proof the earlier Service stop succeeded")
		} else {
			require.NoError(t, shutdownErr)
		}
		pids, readErr := os.ReadDir(evidence)
		require.NoError(t, readErr)
		require.NotEmpty(t, pids)
		for _, entry := range pids {
			pid := strings.TrimPrefix(entry.Name(), "pid-")
			out, psErr := exec.CommandContext(fixture.Context(t), "ps", "-p", pid, "-o", "pid=").CombinedOutput()
			var absent *exec.ExitError
			require.ErrorAs(t, psErr, &absent)
			require.Equal(t, 1, absent.ExitCode())
			require.Empty(t, strings.TrimSpace(string(out)))
		}
		t.Log("cleanup readback: all owned peer PIDs absent after native release; RPC listener closed")
	})
	t.Cleanup(func() {
		select {
		case <-gate.release:
		default:
			close(gate.release)
		}
	})
	return c, requests, project, svc
}

func ticket08Wait(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-fixture.Context(t).Done():
		t.Fatal("gate not reached")
	}
}

func ticket08Request(t *testing.T, ch <-chan events.InteractionRequested) events.InteractionRequested {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-fixture.Context(t).Done():
		t.Fatal("interaction not delivered")
		return events.InteractionRequested{}
	}
}

func ticket08Session(t *testing.T, c *client.Client, project, name string) resource.SessionRef {
	t.Helper()
	cwd := filepath.Join(project, name)
	require.NoError(t, os.MkdirAll(cwd, 0o700))
	var s rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&s)(c.CreateSessionV7(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: name}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd}}})))
	return resource.SessionRef{NativeID: s.Status.Agent.SessionID}
}

func TestTicket08CloseRevokesQueuedAuthorityAndDrains(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			gate := &ticket08Gate{item: fixture.MessageItemID(kind, "before-close"), entered: make(chan struct{}), release: make(chan struct{})}
			c, requests, project, _ := ticket08HTTP(t, kind, gate)
			ref := ticket08Session(t, c, project, "active")
			healthy := ticket08Session(t, c, project, "healthy")
			observer, err := c.Subscribe(fixture.Context(t), ref)
			require.NoError(t, err)
			defer observer.Close()
			require.NoError(t, fixture.DiscardResult(c.SendPromptV7(fixture.Context(t), ref, (runtime.Input{Content: []events.ContentBlock{events.Text("hello")}}).WithID(), nil)))
			current := ticket08Request(t, requests)
			ticket08Wait(t, gate.entered)
			for {
				e, nextErr := observer.Next(fixture.Context(t))
				require.NoError(t, nextErr)
				if p, ok := e.Payload().(events.InteractionRequested); ok && p.Interaction == current.Interaction {
					break
				}
			}
			queued := ticket08Request(t, requests)
			require.NotEqual(t, current.Interaction, queued.Interaction)
			require.Equal(t, "current", current.Request.ToolCallID)
			require.Equal(t, "queued", queued.Request.ToolCallID)
			closed := make(chan error, 1)
			go func() { closed <- fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)) }()
			deadline := fixture.Context(t)
			for {
				var s rpcwire.SessionV7
				require.NoError(t, fixture.SaveResult(&s)(c.GetSessionV7(deadline, ref)))
				if string(s.Status.State) == "closing" {
					break
				}
				require.NoError(t, deadline.Err())
			}
			for _, p := range []events.InteractionRequested{current, queued} {
				answerErr := c.AnswerV7(fixture.Context(t), fixture.RefV7(ref), string(p.Interaction), map[string]any{"outcome": "selected", "optionId": "allow-once"}, nil)
				var public *transport.Error
				require.ErrorAs(t, answerErr, &public)
				require.Equal(t, "conflict", public.Code, "valid old answer must be rejected by lifecycle authority, not malformed input")
			}
			close(gate.release)
			select {
			case err := <-closed:
				require.NoError(t, err)
			case <-fixture.Context(t).Done():
				t.Fatal("close failed to drain")
			}
			seen := map[string]bool{}
			var queuedID string
			for queuedID == "" {
				e, nextErr := observer.Next(fixture.Context(t))
				require.NoError(t, nextErr)
				seen[e.EventID] = true
				if message, ok := e.Payload().(events.AgentMessage); ok && message.MessageID == fixture.MessageItemID(kind, "queued-last") {
					queuedID = e.EventID
				}
			}
			page := awaitRPCHistory(t, c, ref, store.HistoryQuery{}, queuedID)
			facts := map[string]string{}
			expectedFacts := []string{"before-close", "queued-last", "cancel-final"}
			for _, e := range page.Events {
				if p, ok := e.Payload().(events.AgentMessage); ok {
					for _, id := range expectedFacts {
						if p.MessageID != fixture.MessageItemID(kind, id) {
							continue
						}
						require.Equal(t, []events.ContentBlock{events.Text("complete " + id)}, p.Content)
						facts[id] = e.EventID
					}
				}
			}
			for _, id := range []string{"before-close", "queued-last"} {
				require.NotEmpty(t, facts[id], "lost complete fact %s", id)
			}
			require.Empty(t, facts["cancel-final"], "close must not inject a native cancellation")
			require.Equal(t, queuedID, facts["queued-last"])
			for _, id := range []string{"before-close", "queued-last"} {
				require.True(t, seen[facts[id]], "fact must be published before retiring binding")
			}
			for _, p := range []events.InteractionRequested{current, queued} {
				answerErr := c.AnswerV7(fixture.Context(t), fixture.RefV7(ref), string(p.Interaction), map[string]any{"outcome": "selected", "optionId": "allow-once"}, nil)
				var public *transport.Error
				require.ErrorAs(t, answerErr, &public)
				require.Equal(t, "conflict", public.Code, "valid old answer must be rejected by lifecycle authority, not malformed input")
			}
			healthyObserver, err := c.Subscribe(fixture.Context(t), healthy)
			require.NoError(t, err)
			defer healthyObserver.Close()
			require.NoError(t, fixture.DiscardResult(c.SendPromptV7(fixture.Context(t), healthy, (runtime.Input{Content: []events.ContentBlock{events.Text("still healthy")}}).WithID(), nil)))
			healthyID := fixture.MessageItemID(kind, "healthy-fact")
			for {
				e, nextErr := healthyObserver.Next(fixture.Context(t))
				require.NoError(t, nextErr)
				if p, ok := e.Payload().(events.AgentMessage); ok && p.MessageID == healthyID {
					break
				}
			}
			require.NoError(t, c.StopRuntime(fixture.Context(t), "agent", nil))
		})
	}
}

func TestTicket08StopDuringLoadPreservesFactsAndCleanupResponsibility(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		for _, unknown := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unknown=%t", kind, unknown), func(t *testing.T) {
				gate := &ticket08Gate{item: "saved-last", entered: make(chan struct{}), release: make(chan struct{})}
				entered := make(chan struct{})
				c, _, project, svc := ticket08HTTP(t, kind, gate, func(core *ticket08Core) {
					core.cancelEntered = entered
					core.loseCleanupAck = unknown
				})
				accepted, err := svc.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "imported"}, RuntimeRef: "agent", Cwd: project, SessionID: "11111111-1111-4111-8111-111111111111"})
				require.NoError(t, err)
				ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
				ticket08Wait(t, gate.entered)
				var before store.HistoryPage
				require.Eventually(t, func() bool {
					return fixture.SaveResult(&before)(svc.ListHistoryEvents(ref, store.HistoryQuery{})) == nil && len(before.Events) == 1
				}, 5*time.Second, 10*time.Millisecond)
				require.Len(t, before.Events, 1)
				require.Equal(t, "saved-first", before.Events[0].Replay.NativeRecordID)
				stopped := make(chan error, 1)
				go func() { stopped <- c.StopRuntime(fixture.Context(t), "agent", nil) }()
				ticket08Wait(t, entered)
				require.Error(t, fixture.DiscardResult(c.SendPromptV7(fixture.Context(t), ref, (runtime.Input{Content: []events.ContentBlock{events.Text("must not dispatch")}}).WithID(), nil)))
				close(gate.release)
				select {
				case err := <-stopped:
					if unknown {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}
				case <-fixture.Context(t).Done():
					t.Fatal("stop failed to drain")
				}
				session, err := svc.GetSession(ref)
				require.NoError(t, err)
				require.NotNil(t, session.Status.HistoryLoad)
				status := session.Status.HistoryLoad
				require.Equal(t, accepted.LoadID, status.LoadID)
				require.Equal(t, "canceled", status.Phase)
				require.False(t, status.DeliveryCompleted, "an interrupted import is never complete")
				require.Equal(t, !unknown, status.CleanupCompleted)
				// An unknown native release can return before the lane drains.
				// Wait for the exact fact the gate already observed, not the
				// metadata watermark captured by that earlier response.
				after := fixture.AwaitHistory(t, gate.targetEventID, func(page *store.HistoryPage) error {
					return fixture.SaveResult(page)(svc.ListHistoryEvents(ref, store.HistoryQuery{}))
				})
				require.Len(t, after.Events, 2)
				require.Equal(t, before.Events[0].EventID, after.Events[0].EventID, "committed prefix cannot be replaced on stop")
				for i, id := range []string{"saved-first", "saved-last"} {
					require.Equal(t, id, after.Events[i].Replay.NativeRecordID)
					require.Equal(t, accepted.LoadID, after.Events[i].Replay.LoadID)
				}
				var runtimeState resource.Runtime
				require.NoError(t, c.GetRuntime(fixture.Context(t), "agent", &runtimeState))
				if unknown {
					require.NotEqual(t, "stopped", runtimeState.Status.State)
					require.NotNil(t, status.Error)
				} else {
					require.Equal(t, "stopped", runtimeState.Status.State)
				}
			})
		}
	}
}
