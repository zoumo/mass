package componentintegration_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/wal"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

const (
	standaloneNativeMarker = "standalone-live-native-marker"
	attachedNativeMarker   = "attached-live-native-marker"
)

func TestNativeLiveSubscriptionAndHistoryAcrossRestart(t *testing.T) {
	for _, metadataBackend := range []string{"file", "sqlite"} {
		t.Run(metadataBackend, func(t *testing.T) {
			testNativeLiveAcrossRestart(t, metadataBackend)
		})
	}
}

func testNativeLiveAcrossRestart(t *testing.T, metadataBackend string) {
	t.Helper()
	for _, mode := range []struct {
		name     string
		disabled bool
	}{{name: "default"}, {name: "disabled", disabled: true}} {
		t.Run(mode.name, func(t *testing.T) {
			storeRoot := t.TempDir()
			peer := &restartPeer{work: t.TempDir(), requests: map[string][]string{}, nativeMarkers: true}
			address, _ := peer.listen(t, "tcp", "127.0.0.1:0", false)
			cwd := filepath.Join(peer.work, "native-live")
			require.NoError(t, os.Mkdir(cwd, 0o700))
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			c, closeFirst := nativeLiveClient(t, storeRoot, metadataBackend)
			require.NoError(t, c.CreateRuntime(ctx, resource.Runtime{
				Metadata: resource.Metadata{Name: "agent"},
				Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{
					"connect": map[string]any{"url": "ws://" + address},
				}},
			}, nil))
			var session rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&session)(c.CreateSessionV7(ctx, resource.Session{
				Metadata: resource.Metadata{Namespace: "default", Name: "native-live"},
				Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{
					Cwd: cwd, DisableNativeEvents: mode.disabled,
				}},
			})))
			ref := resource.SessionRef{NativeID: session.Status.Agent.SessionID}
			firstContent := []events.ContentBlock{events.Text("hello before restart")}
			secondContent := []events.ContentBlock{events.Text("hello after restart")}
			wantIDs := observeNativePrompt(t, ctx, c, ref, mode.disabled, firstContent)
			awaitRPCHistory(t, c, ref, store.HistoryQuery{Types: []string{"agent.message"}}, wantIDs[len(wantIDs)-1])
			assertNativeFreeHistory(t, ctx, c, ref, wantIDs)
			closeFirst()

			c, closeSecond := nativeLiveClient(t, storeRoot, metadataBackend)
			require.NoError(t, fixture.SaveResult(&session)(c.GetSessionV7(ctx, ref)))
			require.Equal(t, mode.disabled, session.Spec.DisableNativeEvents)
			assertNativeFreeHistory(t, ctx, c, ref, wantIDs)
			require.NoError(t, fixture.SaveResult(&session)(c.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
			require.Equal(t, mode.disabled, session.Spec.DisableNativeEvents)
			wantIDs = append(wantIDs, observeNativePrompt(t, ctx, c, ref, mode.disabled, secondContent)...)
			awaitRPCHistory(t, c, ref, store.HistoryQuery{Types: []string{"agent.message"}}, wantIDs[len(wantIDs)-1])
			assertNativeFreeHistory(t, ctx, c, ref, wantIDs)
			closeSecond()

			bindings, err := filepath.Glob(filepath.Join(storeRoot, "sessions", "default", "native-live", "eventlogs", "*"))
			require.NoError(t, err)
			require.Len(t, bindings, 1)
			log, err := wal.Open(bindings[0], &wal.Options{LogFormat: wal.Binary, NoSync: true})
			require.NoError(t, err)
			defer func() { require.NoError(t, log.Close()) }()
			last, err := log.LastIndex()
			require.NoError(t, err)
			var ids []string
			var handoffContent [][]events.ContentBlock
			var gaps int
			for position := uint64(1); position <= last; position++ {
				raw, readErr := log.Read(position)
				require.NoError(t, readErr)
				var event events.SessionEvent
				require.NoError(t, events.DecodeSessionEvent(raw, &event))
				switch payload := event.Payload().(type) {
				case events.AgentMessage:
					ids = append(ids, event.EventID)
				case events.HandoffUser:
					require.True(t, event.Private())
					require.Equal(t, &events.AgentOrigin{RuntimeName: "agent", SessionID: ref.NativeID}, event.Agent)
					handoffContent = append(handoffContent, payload.Content)
				case events.HistoryCoverage:
					require.Equal(t, "missing_initial_turns_page", payload.Reason)
					gaps++
				default:
					t.Fatalf("unexpected WAL event: %s", event.Type())
				}
				require.Nil(t, event.Native)
				require.NotContains(t, string(raw), standaloneNativeMarker)
				require.NotContains(t, string(raw), attachedNativeMarker)
			}
			require.Equal(t, wantIDs, ids)
			require.Equal(t, [][]events.ContentBlock{firstContent, secondContent}, handoffContent)
			require.Equal(t, 1, gaps)
		})
	}
}

func nativeLiveClient(t *testing.T, root, metadataBackend string) (*client.Client, func()) {
	t.Helper()
	metadata, err := backend.Open(root, metastore.Config{Backend: metadataBackend}, false)
	require.NoError(t, err)
	closeMetadata := sync.OnceFunc(func() { require.NoError(t, metadata.Close()) })
	t.Cleanup(closeMetadata)
	history, err := eventfile.Open(root, false)
	require.NoError(t, err)
	closeHistory := sync.OnceFunc(func() { require.NoError(t, history.Close()) })
	t.Cleanup(closeHistory)
	reg := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": codex.Factory{}})
	svc := service.NewWithOptions(metadata, history, reg, service.Options{})
	const token = "native-live-test"
	handler, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: token}))
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	c := fixture.NewRPCClient(t, server.URL, token, 32)
	closeAll := sync.OnceFunc(func() {
		handler.Shutdown()
		server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		closeHistory()
		closeMetadata()
	})
	t.Cleanup(closeAll)
	return c, closeAll
}

func observeNativePrompt(t *testing.T, ctx context.Context, c *client.Client, ref resource.SessionRef, disabled bool, content []events.ContentBlock) []string {
	t.Helper()
	first, err := c.Subscribe(ctx, ref)
	require.NoError(t, err)
	defer func() { require.NoError(t, first.Close()) }()
	second, err := c.Subscribe(ctx, ref)
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Close()) }()
	require.NoError(t, fixture.DiscardResult(c.SendPromptV7(ctx, ref, (runtime.PromptInput{Content: content}).WithID(), nil)))
	ids := readNativePrompt(t, ctx, first, ref, disabled)
	require.Equal(t, ids, readNativePrompt(t, ctx, second, ref, disabled))
	return ids
}

func readNativePrompt(t *testing.T, ctx context.Context, sub *client.Subscription, ref resource.SessionRef, disabled bool) []string {
	t.Helper()
	var ids, markers []string
	for {
		e, err := sub.Next(ctx)
		require.NoError(t, err)
		require.False(t, e.Private(), "private event reached public subscription: %s", e.Type())
		require.Equal(t, &events.AgentOrigin{RuntimeName: "agent", SessionID: ref.NativeID}, e.Agent)
		if disabled {
			require.Nil(t, e.Native)
			require.NotEqual(t, string(agent.EventSessionNativeEvent), e.Type())
		} else if e.Native != nil {
			require.Equal(t, "codex", e.Native.AgentType)
			if strings.Contains(string(e.Native.Raw), standaloneNativeMarker) {
				require.False(t, e.Persistent())
				require.Equal(t, agent.NativeEventUnsupported, e.Payload().(events.NativeEventPayload).Reason)
				markers = append(markers, standaloneNativeMarker)
			}
		}
		if message, ok := e.Payload().(events.AgentMessage); ok {
			if !disabled {
				require.NotNil(t, e.Native)
				require.Contains(t, string(e.Native.Raw), attachedNativeMarker)
				markers = append(markers, attachedNativeMarker)
			}
			want := []string{"message 0", "message 1"}
			require.Less(t, len(ids), len(want))
			require.Equal(t, []events.ContentBlock{events.Text(want[len(ids)])}, message.Content)
			ids = append(ids, e.EventID)
		}
		if state, ok := e.Payload().(events.StateUpdate); ok && state.State == events.Idle && state.StopReason != "" {
			break
		}
	}
	require.Len(t, ids, 2)
	if !disabled {
		require.Equal(t, []string{standaloneNativeMarker, attachedNativeMarker, attachedNativeMarker}, markers)
	}
	return ids
}

func assertNativeFreeHistory(t *testing.T, ctx context.Context, c *client.Client, ref resource.SessionRef, want []string) {
	t.Helper()
	var page store.HistoryPage
	require.NoError(t, fixture.SaveResult(&page)(c.HistoryV7(ctx, ref, store.HistoryQuery{})))
	var ids []string
	for _, event := range page.Events {
		require.True(t, events.PublicType(event.Type()), "non-public event reached history: %s", event.Type())
		require.Nil(t, event.Native)
		if _, ok := event.Payload().(events.AgentMessage); ok {
			require.Equal(t, &events.AgentOrigin{RuntimeName: "agent", SessionID: ref.NativeID}, event.Agent)
			ids = append(ids, event.EventID)
		}
	}
	require.Equal(t, want, ids)
}
