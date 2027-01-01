package entrypoints_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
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
			source.FreshClaims.Store(true)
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
			var original rpcwire.SessionV7
			if scenario.load {
				if scenario.explicit {
					cwd = alternate
				}
				writeHandoffClaudeHistory(t, config, source.CWD, fixture.ClaudeLoadID)
				require.NoError(t, rpc.StartRuntime(ctx, "source", nil))
				require.NoError(t, fixture.SaveResult(&original)(rpc.ImportSessionV7(ctx, metadata, resource.SessionSpec{RuntimeRef: "source", Cwd: cwd}, fixture.ClaudeLoadID)))
				require.EqualValues(t, "offline", original.Status.State)
				require.Equal(t, fixture.ClaudeLoadID, original.Status.Agent.SessionID)
			} else {
				require.NoError(t, fixture.SaveResult(&original)(rpc.CreateSessionV7(ctx, resource.Session{
					Metadata: metadata,
					Spec:     resource.SessionSpec{RuntimeRef: "source", SessionSpec: runtime.SessionSpec{Cwd: cwd}},
				})))
				writeHandoffClaudeHistory(t, config, source.CWD, original.Status.Agent.SessionID)
			}
			ref := resource.SessionRef{Namespace: metadata.Namespace, Name: metadata.Name}
			assertRoute := func(want, current rpcwire.SessionV7) {
				require.Equal(t, want.Metadata.CreatedAt, current.Metadata.CreatedAt)
				require.Equal(t, want.Status.Agent.SessionID, current.Status.Agent.SessionID)
				require.Equal(t, want.Metadata.Generation, current.Metadata.Generation)
				require.Equal(t, want.Spec, current.Spec)
			}
			assertSource := func(current rpcwire.SessionV7) {
				require.Equal(t, original.Metadata.CreatedAt, current.Metadata.CreatedAt)
				require.Equal(t, original.Status.Agent.SessionID, current.Status.Agent.SessionID)
				require.Equal(t, "source", current.Spec.RuntimeRef.Name)
				require.Equal(t, cwd, current.Spec.Cwd)
			}
			assertSource(original)
			var resumed rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&resumed)(rpc.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
			assertSource(resumed)
			require.Contains(t, strings.Join(source.Trace(), "\n"), `"cwd":"`+source.CWD+`"`)
			require.NoError(t, rpc.StopRuntime(ctx, "source", nil))

			pointAlias(alternate)
			require.NoError(t, fixture.SaveResult(&resumed)(rpc.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
			assertSource(resumed)
			require.Contains(t, strings.Join(source.Trace(), "\n"), "--resume="+original.Status.Agent.SessionID)
			waitHandoffHistoryContext(ctx, t, rpc, ref, "last retained")
			require.NoError(t, fixture.DiscardResult(rpc.CloseSessionV7(ctx, ref, nil)))
			var offline rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&offline)(rpc.GetSessionV7(ctx, ref)))
			require.Equal(t, events.SessionState("offline"), offline.Status.State)
			var savedHistory, retainedHistory store.HistoryPage
			historyQuery := store.HistoryQuery{Types: []string{"agent.message"}}
			require.NoError(t, fixture.SaveResult(&savedHistory)(rpc.HistoryV7(ctx, ref, historyQuery)))
			require.NotEmpty(t, savedHistory.Events)

			pointAlias(t.TempDir())
			before := source.Trace()
			require.ErrorContains(t, fixture.DiscardResult(rpc.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})), "local_workspace_mismatch")
			require.Equal(t, before, source.Trace())
			var after rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&after)(rpc.GetSessionV7(ctx, ref)))
			assertSource(after)
			require.Equal(t, offline.Metadata.Generation, after.Metadata.Generation)
			require.Equal(t, offline.Status, after.Status)
			require.NoError(t, fixture.SaveResult(&retainedHistory)(rpc.HistoryV7(ctx, ref, historyQuery)))
			require.Equal(t, savedHistory.Events, retainedHistory.Events)

			pointAlias(alternate)
			require.NoError(t, fixture.SaveResult(&resumed)(rpc.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
			assertSource(resumed)
			var target *fixture.ConfigNativePeer
			if scenario.explicit {
				require.NoError(t, rpc.StopRuntime(ctx, "source", nil))
				wrong := fixture.NewConfigNativePeer(t, binary, "codex")
				registerHandoffPeer(t, rpc, "wrong", wrong)
				if scenario.load {
					require.NoError(t, os.Remove(alternate))
					require.NoError(t, os.Symlink(wrong.CWD, alternate))
				}
				require.NoError(t, fixture.SaveResult(&resumed)(rpc.GetSessionV7(ctx, ref)))
				require.NoError(t, fixture.SaveResult(&savedHistory)(rpc.HistoryV7(ctx, ref, historyQuery)))
				require.ErrorContains(t, fixture.DiscardResult(rpc.HandoffSessionV7(ctx, ref, resource.SessionHandoffTarget{RuntimeRef: "wrong"})), "local_workspace_mismatch")
				require.Empty(t, codexCwdCalls(t, wrong, "thread/start"))
				require.Empty(t, codexCwdCalls(t, wrong, "turn/start"))
				require.NoError(t, fixture.SaveResult(&after)(rpc.GetSessionV7(ctx, ref)))
				assertRoute(resumed, after)
				require.NoError(t, fixture.SaveResult(&retainedHistory)(rpc.HistoryV7(ctx, ref, historyQuery)))
				require.Equal(t, savedHistory.Events, retainedHistory.Events)
				if scenario.load {
					require.NoError(t, os.Remove(alternate))
					require.NoError(t, os.Symlink(source.CWD, alternate))
				}
				target = fixture.NewConfigNativePeerWithID(t, binary, "claude", source.CWD, "55555555-5555-4555-8555-555555555555")
				registerHandoffPeerWithDir(t, rpc, "target", target, alternate)
			} else {
				target = fixture.NewConfigNativePeerAt(t, binary, "codex", source.CWD)
				registerHandoffPeer(t, rpc, "target", target)
			}
			switched := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "target")
			require.Equal(t, original.Metadata.CreatedAt, switched.Metadata.CreatedAt)
			require.Equal(t, target.ID, switched.Status.Agent.SessionID)
			require.Equal(t, "target", switched.Spec.RuntimeRef.Name)
			require.Equal(t, cwd, switched.Spec.Cwd)
			if scenario.explicit {
				require.Contains(t, strings.Join(target.Trace(), "\n"), `"cwd":"`+source.CWD+`"`)
			} else {
				require.Equal(t, source.CWD, codexCwdCalls(t, target, "thread/start")[0]["cwd"])
			}
			require.NoError(t, rpc.StopRuntime(ctx, "source", nil))

			pointAlias(t.TempDir())
			before = source.Trace()
			require.ErrorContains(t, fixture.DiscardResult(rpc.HandoffSessionV7(ctx, ref, resource.SessionHandoffTarget{RuntimeRef: "source"})), "local_workspace_mismatch")
			require.Equal(t, before, source.Trace())
			require.NoError(t, fixture.SaveResult(&after)(rpc.GetSessionV7(ctx, ref)))
			assertRoute(switched.SessionV7, after)
			pointAlias(alternate)
			require.NoError(t, rpc.StopRuntime(ctx, "source", nil))
			returned := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "source")
			require.Equal(t, original.Metadata.CreatedAt, returned.Metadata.CreatedAt)
			require.Equal(t, "source", returned.Spec.RuntimeRef.Name)
			require.Equal(t, cwd, returned.Spec.Cwd)
			require.NotEqual(t, original.Status.Agent.SessionID, returned.Status.Agent.SessionID)
		})
	}
}
