package componentintegration_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type resumeSettlementMeta struct {
	metastore.MetaStore
	failOffline atomic.Bool
}

func (m *resumeSettlementMeta) UpdateSession(session resource.Session) (resource.Session, error) {
	if session.Status.State == "offline" && m.failOffline.CompareAndSwap(true, false) {
		return resource.Session{}, errors.New("synthetic private status write failure")
	}
	return m.MetaStore.UpdateSession(session)
}

type resumePeerFactory struct {
	runtime.CoreFactory
	created chan runtime.Core
}

func (f resumePeerFactory) New(name string, config runtime.Config) (runtime.Core, error) {
	driver, err := f.CoreFactory.New(name, config)
	if err == nil {
		f.created <- driver
	}
	return driver, err
}

func resumeSpanAttributes(t *testing.T, span sdktrace.ReadOnlySpan) map[string]string {
	t.Helper()
	attrs := map[string]string{}
	for _, attr := range span.Attributes() {
		require.Contains(t, []string{"provider", "outcome", "error.type", "resume.admission_rejection", "resume.pending_settlement"}, string(attr.Key))
		require.Equal(t, attribute.STRING, attr.Value.Type())
		attrs[string(attr.Key)] = attr.Value.AsString()
	}
	require.Empty(t, span.Events())
	require.Empty(t, span.Status().Description)
	return attrs
}

type resumeRejectionCase struct {
	mode        string
	settlement  string
	admission   string
	failStatus  bool
	priorReason string
}

func TestCodexResumeRejectionSettlementOverRPC(t *testing.T) {
	testResumeRejectionSettlementOverRPC(t, "codex", []resumeRejectionCase{
		{mode: "detach-confirmed", settlement: "released"},
		{mode: "detach-confirmed-after-material-restored", settlement: "released", priorReason: resource.SessionReasonRecoveryMissing},
		{mode: "detach-unconfirmed", settlement: "release_unconfirmed", admission: "pending_opening"},
		{mode: "status-commit-fault", settlement: "status_commit_failed", admission: "initial_persistent_state", failStatus: true},
	})
}

func TestClaudeResumeRejectionSettlementOverRPC(t *testing.T) {
	testResumeRejectionSettlementOverRPC(t, "claude", []resumeRejectionCase{
		{mode: "wrong-id-once", settlement: "released"},
	})
}

func testResumeRejectionSettlementOverRPC(t *testing.T, kind string, cases []resumeRejectionCase) {
	t.Helper()
	peer := testpeer.SharedBinary("mass-integration/fixtures/ticket14-recovery-peer")
	if peer == "" {
		peer = filepath.Join(t.TempDir(), "ticket14-recovery-peer")
		cmd := exec.CommandContext(fixture.Context(t), "go", "build", "-o", peer, "github.com/zoumo/mass/massd/tests/testdata/integration/ticket14-recovery-peer")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			ctx := fixture.Context(t)
			dir := t.TempDir()
			work, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			stores, err := massdtest.OpenFileStores(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, stores.Close()) })
			meta := &resumeSettlementMeta{MetaStore: stores.Meta}
			telemetry := newServiceTelemetryFixture(t)
			options := service.Options{}
			telemetry.configure(&options)

			env := map[string]string{"PEER_KIND": kind, "PEER_DIR": dir, "WORK_DIR": work}
			var provider runtime.CoreFactory = codex.Factory{}
			if kind == "claude" {
				provider = claude.Factory{}
				config := t.TempDir()
				project := filepath.Join(config, "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(work, "-"))
				require.NoError(t, os.MkdirAll(project, 0o700))
				env["CLAUDE_CONFIG_DIR"], env["SAVED_TRANSCRIPT_DIR"] = config, project
				env["RESUME_INPUT_MODE"] = tc.mode
			} else {
				env["RESUME_REJECTION_MODE"] = tc.mode
			}
			factory := resumePeerFactory{CoreFactory: provider, created: make(chan runtime.Core, 3)}
			svc := service.NewWithOptions(meta, stores.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{kind: factory}), options)
			wire := filepath.Join(dir, "wire.jsonl")
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				shutdownErr := svc.Shutdown(cleanup)
				if tc.mode == "detach-unconfirmed" {
					var public *runtime.OperationError
					if assert.ErrorAs(t, shutdownErr, &public) {
						assert.Equal(t, "runtime_stop_unsettled", public.Reason)
					}
				} else {
					assert.NoError(t, shutdownErr)
				}
				if shutdownErr != nil {
					select {
					case driver := <-factory.created:
						assert.NoError(t, driver.Stop(cleanup), "release the test-owned peer separately from Service settlement")
					default:
					}
				}
				for _, call := range fixture.ReadNativeCalls(t, wire) {
					if call.Method == "opened" {
						assert.ErrorIs(t, syscall.Kill(call.PID, 0), syscall.ESRCH, "test peer still running")
					}
				}
			})
			_, err = svc.CreateRuntime(resource.Runtime{
				Metadata: resource.Metadata{Name: "agent"},
				Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{
					"executable": peer, "env": testpeer.RuntimeEnv(env),
				}}},
			})
			require.NoError(t, err)
			_, endpoint := pendingRestoreRPCServer(t, svc)
			client := newServiceTestClient(t, endpoint, "test-token")
			t.Cleanup(func() { assert.NoError(t, client.Close()) })
			created, _, err := fixture.CreateThenPrompt(ctx, client, resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "original"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}},
			}, runtime.PromptInput{Content: []events.ContentBlock{events.Text("original durable fact")}})
			require.NoError(t, err)
			ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				var current rpcwire.SessionV7
				assert.NoError(collect, fixture.SaveResult(&current)(client.GetSessionV7(ctx, ref)))
				assert.Equal(collect, events.Idle, current.Status.State)
				var history store.HistoryPage
				assert.NoError(collect, fixture.SaveResult(&history)(client.HistoryV7(ctx, ref, store.HistoryQuery{Types: []string{"agent.message"}})))
				assert.Len(collect, history.Events, 1)
			}, 5*time.Second, 10*time.Millisecond)
			var offline rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&offline)(client.CloseSessionV7(ctx, ref, nil)))
			require.EqualValues(t, "offline", offline.Status.State)
			if tc.priorReason != "" {
				persisted, readErr := stores.Meta.GetSession(ref)
				require.NoError(t, readErr)
				require.NotEmpty(t, persisted.Recovery.RuntimeUID)
				persisted.Status.Reason = tc.priorReason
				persisted, err = stores.Meta.UpdateSession(persisted)
				require.NoError(t, err)
				offline.Status = rpcwire.NewSessionV7(persisted).Status
			}
			var historyBefore, historyAfter store.HistoryPage
			require.NoError(t, fixture.SaveResult(&historyBefore)(client.HistoryV7(ctx, ref, store.HistoryQuery{})))
			require.NotEmpty(t, historyBefore.Events)
			var runtimeBefore, runtimeAfter resource.Runtime
			require.NoError(t, client.GetRuntime(ctx, "agent", &runtimeBefore))

			meta.failOffline.Store(tc.failStatus)
			rejected := fixture.DiscardResult(client.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{}))
			var public *runtime.OperationError
			require.ErrorAs(t, rejected, &public)
			var afterRejection rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&afterRejection)(client.GetSessionV7(ctx, ref)))
			require.NoError(t, fixture.SaveResult(&historyAfter)(client.HistoryV7(ctx, ref, store.HistoryQuery{})))
			require.Equal(t, historyBefore, historyAfter, "a rejected resume must not mutate the original history")
			var second rpcwire.SessionV7
			if tc.admission == "" {
				require.Equal(t, "native_rejected", public.Code)
				if kind == "claude" {
					require.Equal(t, "resume_identity_conflict", public.Reason)
					attempts := claudeResumeAttempts(t, wire, created.Status.Agent.SessionID)
					require.Len(t, attempts, 1)
					require.ErrorIs(t, syscall.Kill(attempts[0], 0), syscall.ESRCH, "the failed Claude resume must release its child before retry")
				} else {
					require.Equal(t, "resume_native_rejected", public.Reason)
				}
				require.Equal(t, offline.Status, afterRejection.Status)
				require.NoError(t, fixture.SaveResult(&second)(client.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
				require.Equal(t, offline.Status.Agent.SessionID, second.Status.Agent.SessionID)
				require.Equal(t, offline.Metadata.CreatedAt, second.Metadata.CreatedAt)
				require.Equal(t, offline.Spec, second.Spec)
			} else {
				require.Equal(t, "outcome_unknown", public.Code)
				switch tc.mode {
				case "detach-unconfirmed":
					require.Equal(t, events.Unknown, afterRejection.Status.State)
				case "status-commit-fault":
					require.EqualValues(t, "opening", afterRejection.Status.State)
				}
				err := fixture.SaveResult(&second)(client.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{}))
				require.ErrorAs(t, err, &public)
				require.Equal(t, runtime.ResumeReasonOwnerConflict, public.Reason)
			}
			if kind == "codex" && tc.admission == "" {
				require.EventuallyWithT(t, func(collect *assert.CollectT) {
					var recovered store.HistoryPage
					if !assert.NoError(collect, fixture.SaveResult(&recovered)(client.HistoryV7(ctx, ref, store.HistoryQuery{}))) ||
						!assert.Len(collect, recovered.Events, len(historyBefore.Events)+1) {
						return
					}
					assert.Equal(collect, historyBefore.Events, recovered.Events[:len(historyBefore.Events)])
					gap := recovered.Events[len(historyBefore.Events)]
					assert.Equal(collect, events.HistoryCoverage{Status: "gap", Reason: "missing_initial_turns_page"}, gap.Payload())
					assert.Equal(collect, &gap.EventID, recovered.SyncedEventID)
				}, 5*time.Second, 10*time.Millisecond)
			} else {
				historyAfter = store.HistoryPage{}
				require.NoError(t, fixture.SaveResult(&historyAfter)(client.HistoryV7(ctx, ref, store.HistoryQuery{})))
				require.Equal(t, historyBefore, historyAfter)
			}
			require.NoError(t, client.GetRuntime(ctx, "agent", &runtimeAfter))
			require.Equal(t, runtimeBefore, runtimeAfter)
			require.Len(t, factory.created, 1, "the same massd runtime driver owns both attempts")

			if kind == "claude" {
				require.Len(t, claudeResumeAttempts(t, wire, created.Status.Agent.SessionID), 2)
			} else {
				assertCodexResumeCalls(t, wire, created.Status.Agent.SessionID, tc.admission == "")
			}
			if tc.failStatus {
				require.NoError(t, svc.ReconcileOpening(ctx, "agent", runtime.Address{Namespace: "one", SessionName: "original"}))
			}

			spans := telemetry.spans("mass.session.resume")
			require.Len(t, spans, 2)
			require.Equal(t, tc.settlement, resumeSpanAttributes(t, spans[0])["resume.pending_settlement"])
			require.Equal(t, tc.admission, resumeSpanAttributes(t, spans[1])["resume.admission_rejection"])
		})
	}
}

func assertCodexResumeCalls(t *testing.T, wire, id string, retried bool) {
	t.Helper()
	calls := fixture.ReadNativeCalls(t, wire)
	var methods []string
	for _, call := range calls {
		require.Equal(t, calls[0].PID, call.PID, "a retry must use the same SDK peer")
		if strings.HasPrefix(call.Method, "thread/") || strings.HasPrefix(call.Method, "turn/") {
			methods = append(methods, call.Method)
		}
		if call.Method == "thread/read" || call.Method == "thread/resume" || call.Method == "thread/unsubscribe" {
			require.Equal(t, id, call.Params["threadId"])
		}
	}
	want := []string{"thread/start", "turn/start", "thread/unsubscribe", "thread/read", "thread/resume", "thread/unsubscribe"}
	if retried {
		want = append(want, "thread/read", "thread/resume", "thread/read")
	}
	require.Equal(t, want, methods, "no replacement, replay or extra native attempt")
}

func claudeResumeAttempts(t *testing.T, wire, id string) []int {
	t.Helper()
	inputs := 0
	var attempts []int
	for _, call := range fixture.ReadNativeCalls(t, wire) {
		switch call.Method {
		case "input":
			inputs++
			require.Equal(t, id, call.Params["sessionId"])
		case "resume_attempt":
			require.Equal(t, id, call.Params["sessionId"])
			attempts = append(attempts, call.PID)
		}
	}
	require.Equal(t, 1, inputs, "only the original create input may reach Claude")
	return attempts
}
