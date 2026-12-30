package entrypoints_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestClaudeEffectiveWorkspaceLifecycle(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		explicit bool
		load     bool
	}{
		{name: "explicit-create", explicit: true},
		{name: "explicit-load", explicit: true, load: true},
		{name: "no-override"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			daemon := ticket08Daemon(t)
			rpc := fixture.NewRPCClient(t, daemon.url, "")
			ctx := fixture.Context(t)
			binary := fixtureBinary(t, "live-config-peer")
			source := fixture.NewConfigNativePeer(t, binary, "claude")
			alias := filepath.Join(t.TempDir(), "effective")
			alternate := filepath.Join(t.TempDir(), "same-directory")
			require.NoError(t, os.Symlink(source.CWD, alias))
			require.NoError(t, os.Symlink(source.CWD, alternate))
			pointAlias := func(dir string) {
				require.NoError(t, os.Remove(alias))
				require.NoError(t, os.Symlink(dir, alias))
			}
			cwd, launchDir := alias, ""
			if scenario.explicit {
				cwd, launchDir = t.TempDir(), alias
			}
			config := registerHandoffPeerWithDir(t, rpc, "source", source, launchDir)
			metadata := resource.Metadata{Namespace: "one", Name: "claude-workspace"}
			var original resource.Session
			if scenario.load {
				writeHandoffClaudeHistory(t, config, source.CWD, fixture.ClaudeLoadID)
				require.NoError(t, rpc.StartRuntime(ctx, "source", nil))
				var accepted resource.SessionLoadAccepted
				require.NoError(t, rpc.LoadSession(ctx, resource.SessionLoad{
					Metadata: metadata, RuntimeRef: "source", Cwd: cwd, SessionID: fixture.ClaudeLoadID,
				}, &accepted))
				ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
				require.Eventually(t, func() bool {
					return rpc.GetSession(ctx, ref, &original) == nil && original.Status.HistoryLoad != nil &&
						original.Status.HistoryLoad.Phase == "completed" && original.Status.HistoryLoad.NativeVerified
				}, 5*time.Second, 10*time.Millisecond)
				require.Equal(t, fixture.ClaudeLoadID, original.Status.NativeID)
			} else {
				require.NoError(t, rpc.CreateSession(ctx, resource.Session{
					Metadata: metadata,
					Spec:     resource.SessionSpec{RuntimeRef: "source", SessionSpec: runtime.SessionSpec{Cwd: cwd}},
				}, &original))
				writeHandoffClaudeHistory(t, config, source.CWD, original.Status.NativeID)
			}
			ref := resource.SessionRef{SessionID: original.Status.SessionID}
			assertRoute := func(want, current resource.Session) {
				require.Equal(t, want.Status.SessionID, current.Status.SessionID)
				require.Equal(t, want.Status.NativeID, current.Status.NativeID)
				require.Equal(t, want.Metadata.Generation, current.Metadata.Generation)
				require.Equal(t, want.Spec, current.Spec)
			}
			assertSource := func(current resource.Session) {
				require.Equal(t, ref.SessionID, current.Status.SessionID)
				require.Equal(t, original.Status.NativeID, current.Status.NativeID)
				require.Equal(t, "source", current.Spec.RuntimeRef)
				require.Equal(t, cwd, current.Spec.Cwd)
			}
			assertSource(original)
			require.Contains(t, strings.Join(source.Trace(), "\n"), `"cwd":"`+source.CWD+`"`)
			var resumed resource.Session
			require.NoError(t, rpc.ResumeSession(ctx, ref, &resumed))
			assertSource(resumed)
			require.NoError(t, rpc.StopRuntime(ctx, "source", nil))

			pointAlias(alternate)
			require.NoError(t, rpc.ResumeSession(ctx, ref, &resumed))
			assertSource(resumed)
			require.Contains(t, strings.Join(source.Trace(), "\n"), "--resume="+original.Status.NativeID)
			waitHandoffHistoryContext(ctx, t, rpc, ref, "last retained")
			require.NoError(t, rpc.CloseSession(ctx, ref, nil))
			var offline resource.Session
			require.NoError(t, rpc.GetSession(ctx, ref, &offline))
			require.Equal(t, events.SessionState("offline"), offline.Status.State)
			var savedHistory, retainedHistory store.HistoryPage
			historyQuery := store.HistoryQuery{Types: []string{"agent.message"}}
			require.NoError(t, rpc.History(ctx, ref, historyQuery, &savedHistory))
			require.NotEmpty(t, savedHistory.Events)

			pointAlias(t.TempDir())
			before := source.Trace()
			prompt := runtime.Input{InputID: "workspace-check", Content: []events.ContentBlock{events.Text("Do not send to another directory")}}
			var transition resource.SessionTransition
			require.ErrorContains(t, rpc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{Prompt: &prompt}, &transition), "local_workspace_mismatch")
			require.Equal(t, before, source.Trace())
			var after resource.Session
			require.NoError(t, rpc.GetSession(ctx, ref, &after))
			assertSource(after)
			require.Equal(t, offline.Metadata.Generation, after.Metadata.Generation)
			require.Equal(t, offline.Status, after.Status)
			require.NoError(t, rpc.History(ctx, ref, historyQuery, &retainedHistory))
			require.Equal(t, savedHistory.Events, retainedHistory.Events)

			pointAlias(alternate)
			require.NoError(t, rpc.ResumeSession(ctx, ref, &resumed))
			assertSource(resumed)
			var target *fixture.ConfigNativePeer
			if scenario.explicit {
				require.NoError(t, rpc.StopRuntime(ctx, "source", nil))
				wrong := fixture.NewConfigNativePeer(t, binary, "codex")
				registerHandoffPeer(t, rpc, "wrong", wrong)
				require.NoError(t, rpc.GetSession(ctx, ref, &resumed))
				require.NoError(t, rpc.History(ctx, ref, historyQuery, &savedHistory))
				require.ErrorContains(t, rpc.HandoffSession(ctx, ref, resource.SessionHandoff{
					Target: resource.SessionHandoffTarget{RuntimeRef: "wrong"}, Prompt: &prompt,
				}, &transition), "local_workspace_mismatch")
				require.Empty(t, codexCwdCalls(t, wrong, "thread/start"))
				require.Empty(t, codexCwdCalls(t, wrong, "turn/start"))
				require.NoError(t, rpc.GetSession(ctx, ref, &after))
				assertRoute(resumed, after)
				require.NoError(t, rpc.History(ctx, ref, historyQuery, &retainedHistory))
				require.Equal(t, savedHistory.Events, retainedHistory.Events)
				target = fixture.NewConfigNativePeerWithID(t, binary, "claude", source.CWD, "55555555-5555-4555-8555-555555555555")
				registerHandoffPeerWithDir(t, rpc, "target", target, alternate)
			} else {
				target = fixture.NewConfigNativePeerAt(t, binary, "codex", source.CWD)
				registerHandoffPeer(t, rpc, "target", target)
			}
			switched := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "target", "--without-history")
			require.Equal(t, ref.SessionID, switched.Status.SessionID)
			require.Equal(t, target.ID, switched.Status.NativeID)
			require.Equal(t, "target", switched.Spec.RuntimeRef)
			require.Equal(t, cwd, switched.Spec.Cwd)
			if scenario.explicit {
				require.Contains(t, strings.Join(target.Trace(), "\n"), `"cwd":"`+source.CWD+`"`)
			} else {
				require.Equal(t, source.CWD, codexCwdCalls(t, target, "thread/start")[0]["cwd"])
			}
			require.NoError(t, rpc.StopRuntime(ctx, "source", nil))

			pointAlias(t.TempDir())
			before = source.Trace()
			require.ErrorContains(t, rpc.HandoffSession(ctx, ref, resource.SessionHandoff{
				Target: resource.SessionHandoffTarget{RuntimeRef: "source"}, Prompt: &prompt,
			}, &transition), "local_workspace_mismatch")
			require.Equal(t, before, source.Trace())
			require.NoError(t, rpc.GetSession(ctx, ref, &after))
			assertRoute(switched.Session, after)
			pointAlias(alternate)
			require.NoError(t, rpc.StopRuntime(ctx, "source", nil))
			returned := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "source", "--without-history")
			assertSource(returned.Session)
		})
	}
}
