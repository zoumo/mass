//go:build darwin || linux

package server

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func TestUnixSocketExternalMassd(t *testing.T) {
	const token = "core-fixture-token"
	base, err := filepath.EvalSymlinks("/tmp")
	require.NoError(t, err)
	t.Setenv("GOTMPDIR", base)
	state, dir := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	socket := filepath.Join(dir, "massd.sock")
	require.NoError(t, os.WriteFile(filepath.Join(state, "token"), []byte(token), 0o600))
	path := filepath.Join(state, "core.yaml")
	config := "listen: 127.0.0.1:0\nexternalURL: http://127.0.0.1:8560\nmassd:\n  endpoint: ws://mass.invalid\n  socket: " + socket + "\n"
	_, err = loadCoreYAMLForTest(path, strings.NewReader(config))
	require.ErrorContains(t, err, "requires massd.tokenFile")
	config += "  tokenFile: token\n"
	_, err = loadCoreYAMLForTest(path, strings.NewReader(config+"runtimes: []\n"))
	var rejection *model.Error
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, "invalid_argument", rejection.Code)
	require.Equal(t, "Core cannot declare runtimes; configure them in massd", rejection.Message)
	cfg, err := loadCoreYAMLForTest(path, strings.NewReader(config))
	require.NoError(t, err)
	require.Equal(t, socket, cfg.Massd.Socket)
	require.Equal(t, filepath.Join(state, "token"), cfg.Massd.TokenFile)

	listener, err := unixsocket.Listen(socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	handler, err := transport.New(nil, transport.Options{Token: token, WriteTimeout: time.Second, ServerVersion: "unix-test"})
	require.NoError(t, err)
	httpServer := httptest.NewUnstartedServer(handler)
	require.NoError(t, httpServer.Listener.Close())
	httpServer.Listener = listener
	httpServer.Start()
	t.Cleanup(func() {
		handler.Shutdown()
		httpServer.Close()
	})
	server, err := StartWithContext(t.Context(), cfg, TelemetryOptions{})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- server.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, server.Shutdown(ctx))
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Error("Core did not stop serving")
		}
	})
	peer, err := server.massClient()
	require.NoError(t, err)
	defer peer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var result rpcwire.Initialized
	require.NoError(t, peer.Initialize(ctx, nil, &result))
	require.Equal(t, rpcwire.Version, result.ProtocolVersion)
	require.Equal(t, "unix-test", result.ServerInfo.Version)
}
