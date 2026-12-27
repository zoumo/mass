//go:build darwin || linux

package sharedmassd

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
)

func TestSharedMassdProbeRequiresWebSocketInitialization(t *testing.T) {
	base, err := filepath.EvalSymlinks("/tmp")
	require.NoError(t, err)
	home, err := os.MkdirTemp(base, "m4-probe-")
	require.NoError(t, err)
	serverExited := true
	t.Cleanup(func() {
		if serverExited {
			assert.NoError(t, os.RemoveAll(home))
		} else {
			t.Errorf("preserving probe fixture at %s: server exit was not confirmed", home)
		}
	})
	t.Setenv("HOME", home)
	paths, err := userLayout()
	require.NoError(t, err)
	require.NoError(t, paths.prepare())
	require.NoError(t, paths.prepareData())
	require.NoError(t, paths.prepareToken())
	token, err := paths.readToken()
	require.NoError(t, err)
	listener, err := unixsocket.Listen(paths.socket)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, listener.Close()) })
	settings := Settings{DataRoot: paths.data, Version: "test-version"}
	daemon := &Daemon{Settings: settings, paths: paths, token: token}
	broken := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusServiceUnavailable)
	})
	handler, err := daemon.Publish(broken, func() bool { return true }, func() {})
	require.NoError(t, err)
	server := &http.Server{Handler: handler}
	done := make(chan error, 1)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if !assert.NoError(t, server.Shutdown(ctx)) {
			assert.NoError(t, server.Close())
		}
		select {
		case err := <-done:
			serverExited = true
			assert.ErrorIs(t, err, http.ErrServerClosed)
		case <-time.After(2 * time.Second):
		}
	})
	serverExited = false
	go func() { done <- server.Serve(listener) }()
	_, err = paths.probe(t.Context(), daemon.Version)
	require.ErrorContains(t, err, "WebSocket initialization failed")
}
