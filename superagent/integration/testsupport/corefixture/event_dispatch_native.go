package corefixture

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	massdserver "github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func StartNativeMASSD(t *testing.T, massd string, spec resource.RuntimeSpec) (string, *client.Client, string) {
	t.Helper()
	dir := t.TempDir()
	config := filepath.Join(dir, "massd.yaml")
	WriteFile(t, config, "{}")
	data := filepath.Join(dir, "massd")
	cmd := exec.CommandContext(context.Background(), massd, "--listen", "127.0.0.1:0", "--config", config, "--data", data, "--session-idle-timeout", "0")
	cmd.Env = []string{"HOME=" + dir, "PATH=" + dir, RaceEnv()}
	log, err := os.Create(filepath.Join(dir, "massd.log"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, log.Close()) })
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = log
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var startup struct {
		URL string `json:"url"`
	}
	t.Cleanup(func() {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Errorf("signal massd: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				data, _ := os.ReadFile(log.Name())
				t.Errorf("massd shutdown: %v\n%s", err, data)
			}
		// The CLI drains HTTP after the instance settles and closes its RPC connections.
		case <-time.After(massdserver.ShutdownTimeout + 10*time.Second):
			_ = cmd.Process.Kill()
			<-done //nolint:errcheck // The forced-kill exit result is not actionable.
			data, _ := os.ReadFile(log.Name())
			t.Errorf("massd did not settle:\n%s", data)
		}
		if startup.URL != "" {
			c, err := client.New(startup.URL, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
			require.NoError(t, err)
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.Error(t, c.Initialize(ctx, nil, nil))
		}
		t.Logf("massd process released pid=%d", cmd.Process.Pid)
	})
	require.NoError(t, json.NewDecoder(stdout).Decode(&startup))
	require.NotEmpty(t, startup.URL)
	c, err := client.New(startup.URL, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	r := resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: spec}
	require.NoError(t, c.CreateRuntime(t.Context(), r, nil))
	return startup.URL, c, data
}
