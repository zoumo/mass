package entrypoints_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestCodexProcessExitDuringSessionOperation(t *testing.T) {
	for _, test := range []struct{ operation, method string }{
		{"open", "thread/start"},
		{"open-input", "turn/start"},
		{"resume", "thread/resume"},
		{"resume-input", "turn/start"},
		{"load", "thread/read"},
	} {
		t.Run(test.operation, func(t *testing.T) {
			daemon := ticket08Daemon(t)
			client := fixture.NewRPCClient(t, daemon.url, "")
			ctx := fixture.Context(t)
			pidPath := filepath.Join(t.TempDir(), "pid")
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, client.CreateRuntime(ctx, resource.Runtime{
				Metadata: resource.Metadata{Name: "exit"},
				Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{
					"executable": fixtureBinary(t, "lifecycle-peer"),
					"env": testpeer.RuntimeEnv(map[string]string{
						"PEER_PID": pidPath, "PEER_CONTROL": "exit-on-" + test.method,
					}),
				}}},
			}, nil))
			require.NoError(t, client.StartRuntime(ctx, "exit", nil))
			session := resource.Session{
				Metadata: resource.Metadata{Namespace: "demo", Name: "original"},
				Spec:     resource.SessionSpec{RuntimeRef: "exit", SessionSpec: runtime.SessionSpec{Cwd: cwd}},
			}
			input := runtime.PromptInput{Content: []events.ContentBlock{events.Text("only once")}}
			var original rpcwire.SessionV7
			switch test.operation {
			case "open", "open-input":
				var err error
				original, err = client.CreateSessionV7(ctx, session)
				if test.operation == "open" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					receipt, err := client.SendPromptV7(ctx, resource.SessionRef{NativeID: original.Status.Agent.SessionID}, input.WithID(), nil)
					require.Error(t, err)
					require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
				}
			case "resume", "resume-input":
				require.NoError(t, fixture.SaveResult(&original)(client.CreateSessionV7(ctx, session)))
				ref := resource.SessionRef{NativeID: original.Status.Agent.SessionID}
				require.NoError(t, fixture.DiscardResult(client.CloseSessionV7(ctx, ref, nil)))
				resumed, err := client.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})
				if test.operation == "resume-input" {
					require.NoError(t, err)
					require.Equal(t, ref.NativeID, resumed.Status.Agent.SessionID)
					receipt, err := client.SendPromptV7(ctx, ref, input.WithID(), nil)
					require.Error(t, err)
					require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
				} else {
					require.Error(t, err)
				}
			case "load":
				require.Error(t, fixture.DiscardResult(client.ImportSessionV7(ctx, session.Metadata, session.Spec, "imported")))
			}
			var current resource.Runtime
			require.Eventually(t, func() bool {
				return client.GetRuntime(ctx, "exit", &current) == nil && current.Status.State == "stopped"
			}, 5*time.Second, 10*time.Millisecond, "last state %v", &current)
			var page rpcwire.SessionPageV7
			require.NoError(t, client.ListSessions(ctx, resource.SessionQuery{RuntimeRef: "exit"}, &page))
			switch test.operation {
			case "open":
				require.Empty(t, page.Items)
			case "open-input", "resume", "resume-input":
				require.Len(t, page.Items, 1)
				require.Equal(t, original.Status.Agent.SessionID, page.Items[0].Status.Agent.SessionID)
				require.Equal(t, events.SessionState("offline"), page.Items[0].Status.State)
				require.Equal(t, resource.SessionReasonOwnerReleased, page.Items[0].Status.Reason)
			case "load":
				require.Empty(t, page.Items, "failed synchronous import removes its reservation")
			}
			require.NoError(t, client.StartRuntime(ctx, "exit", nil))
			require.NoError(t, client.StopRuntime(ctx, "exit", nil))
			exits, err := os.ReadFile(pidPath + ".exits")
			require.NoError(t, err)
			require.Equal(t, test.method+"\n", string(exits))
		})
	}
}
