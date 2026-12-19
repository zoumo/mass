package drivercontract_test

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestDriverSessionObservationAfterDisconnect(t *testing.T) {
	for _, tc := range []struct{ kind, code, reason string }{
		{"claude", "unavailable", "session_terminated"},
		{"codex", "outcome_unknown", "session_observation_eof"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			driver, pidFile := lifecycleCore(t, tc.kind, "acknowledged")
			session := driver.NewSession(runtime.Address{Namespace: "default", SessionName: "active"})
			stream := session.Events()
			work, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			_, err = session.Open(fixture.Context(t), runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: work}})
			require.NoError(t, err)

			_, err = session.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
			require.NoError(t, err)
			pid, err := os.ReadFile(pidFile)
			require.NoError(t, err)
			id, err := strconv.Atoi(string(pid))
			require.NoError(t, err)
			peer, err := os.FindProcess(id)
			require.NoError(t, err)
			require.NoError(t, peer.Kill())
			for err == nil {
				_, err = stream.Next(fixture.Context(t))
			}
			var operation *runtime.OperationError
			require.ErrorAs(t, err, &operation)
			require.Equal(t, tc.code, operation.Code)
			require.Equal(t, tc.reason, operation.Reason)
		})
	}
}
