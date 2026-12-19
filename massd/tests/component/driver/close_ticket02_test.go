package drivercontract_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestTicket02ActiveCloseCallsSDKAndIsRepeatable(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			d, _ := lifecycleCore(t, kind, "acknowledged")
			session := d.NewSession(runtime.Address{Namespace: "default", SessionName: "active"})
			stream := session.Events()
			readCtx, stop := context.WithCancel(context.Background())
			drained := make(chan struct{})
			go func() {
				defer close(drained)
				for {
					if _, err := stream.Next(readCtx); err != nil {
						return
					}
				}
			}()
			t.Cleanup(func() { stop(); <-drained })
			work, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			_, err = session.Open(fixture.Context(t), runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: work}})
			require.NoError(t, err)
			_, err = session.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("still running")}})
			require.NoError(t, err)

			require.NoError(t, session.Close(fixture.Context(t)), "active/sending close must reach the SDK")
			require.NoError(t, session.Close(fixture.Context(t)), "repeated SDK close must be idempotent")
			_, err = session.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("closed")}})
			require.Error(t, err)
		})
	}
}
