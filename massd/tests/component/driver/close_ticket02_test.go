package drivercontract_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestTicket02ActiveCloseCallsSDKAndIsRepeatable(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			d, stream, _ := lifecycleDriver(t, kind, "acknowledged")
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
			opened, err := d.OpenSession(fixture.Context(t), runtime.Address{Namespace: "default", SessionName: "active"}, runtime.SessionSpec{Cwd: work})
			require.NoError(t, err)
			_, err = d.SendPrompt(fixture.Context(t), opened.SessionID, runtime.Input{Content: []events.ContentBlock{events.Text("still running")}})
			require.NoError(t, err)

			require.NoError(t, d.CloseSession(fixture.Context(t), opened.SessionID), "active/sending close must reach the SDK")
			require.NoError(t, d.CloseSession(fixture.Context(t), opened.SessionID), "repeated SDK close must be idempotent")
			_, err = d.SendPrompt(fixture.Context(t), opened.SessionID, runtime.Input{Content: []events.ContentBlock{events.Text("closed")}})
			require.Error(t, err)
		})
	}
}
