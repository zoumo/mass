package entrypoints_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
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
			input := runtime.Input{Content: []events.ContentBlock{events.Text("only once")}}
			var accepted resource.SessionLoadAccepted
			var original resource.Session
			switch test.operation {
			case "open", "open-input":
				var created resource.SessionCreated
				err := client.CreateSessionWithInput(ctx, resource.SessionCreateInput{Metadata: session.Metadata, Spec: session.Spec, InitialInput: new(input.WithID())}, &created)
				if test.operation == "open" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					require.NotNil(t, created.InitialInputError)
					original = created.Session
				}
			case "resume", "resume-input":
				require.NoError(t, client.CreateSession(ctx, session, &original))
				ref := resource.SessionRef{SessionID: original.Status.SessionID}
				require.NoError(t, client.CloseSession(ctx, ref, nil))
				var resumed resource.SessionResumed
				err := client.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: new(input.WithID())}, &resumed)
				if test.operation == "resume-input" {
					require.NoError(t, err)
					require.Equal(t, ref.SessionID, resumed.Status.SessionID)
					require.NotNil(t, resumed.InitialInputError)
				} else {
					require.Error(t, err)
				}
			case "load":
				require.NoError(t, client.LoadSession(ctx, resource.SessionLoad{
					RuntimeRef: "exit", Cwd: cwd,
					Metadata: session.Metadata, SessionID: "imported",
				}, &accepted))
			}
			var current resource.Runtime
			require.Eventually(t, func() bool {
				return client.GetRuntime(ctx, "exit", &current) == nil && current.Status.State == "stopped"
			}, 5*time.Second, 10*time.Millisecond, "last state %v", &current)
			var page resource.SessionPage
			require.NoError(t, client.ListSessions(ctx, resource.SessionQuery{RuntimeRef: "exit"}, &page))
			switch test.operation {
			case "open":
				require.Empty(t, page.Items)
			case "open-input", "resume", "resume-input":
				require.Len(t, page.Items, 1)
				require.Equal(t, original.Status.SessionID, page.Items[0].Status.SessionID)
				require.Equal(t, events.SessionState("offline"), page.Items[0].Status.State)
				require.Equal(t, resource.SessionReasonOwnerReleased, page.Items[0].Status.Reason)
			case "load":
				require.Len(t, page.Items, 1)
				status := page.Items[0].Status
				require.Equal(t, accepted.Session.Status.SessionID, status.SessionID)
				require.Equal(t, "imported", status.NativeID)
				require.Equal(t, events.SessionState("offline"), status.State)
				require.Equal(t, accepted.LoadID, status.HistoryLoad.LoadID)
				require.Equal(t, "failed", status.HistoryLoad.Phase)
				require.True(t, status.HistoryLoad.CleanupCompleted)
			}
			require.NoError(t, client.StartRuntime(ctx, "exit", nil))
			require.NoError(t, client.StopRuntime(ctx, "exit", nil))
			exits, err := os.ReadFile(pidPath + ".exits")
			require.NoError(t, err)
			require.Equal(t, test.method+"\n", string(exits))
		})
	}
}
