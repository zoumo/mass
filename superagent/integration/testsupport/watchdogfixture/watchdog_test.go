package watchdogfixture

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

type requestCompletionHandler struct {
	slog.Handler
	finish func()
}

func (requestCompletionHandler) Enabled(context.Context, slog.Level) bool { return true }

func (handler requestCompletionHandler) Handle(_ context.Context, record slog.Record) error {
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "phase" && attr.Value.String() == "finished" {
			handler.finish()
			return false
		}
		return true
	})
	return nil
}

func TestCoreCleanupReportsHTTPDrainTimeout(t *testing.T) {
	finished := make(chan struct{})
	logger := slog.New(requestCompletionHandler{
		Handler: slog.DiscardHandler,
		finish:  sync.OnceFunc(func() { close(finished) }),
	})
	config, server, served := startCore(t, logger)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		require.NoError(t, stopCore(ctx, server, served))
	})
	token, err := coreserver.ReadOperatorToken(config.AdminTokenPath())
	require.NoError(t, err)

	address := strings.TrimPrefix(server.Endpoint(), "http://")
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp", address)
	require.NoError(t, err)
	continued := false
	t.Cleanup(func() {
		assert.NoError(t, conn.Close())
		if !continued {
			return
		}
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for the interrupted HTTP handler to finish")
		}
	})
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = fmt.Fprintf(conn, "POST %s/scheduled-tasks HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n", coreserver.APIPrefix, address, token)
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusContinue, response.StatusCode)
	continued = true
	select {
	case <-finished:
		t.Fatal("HTTP handler finished before the drain deadline was exercised")
	default:
	}

	ctx, cancel := context.WithDeadline(t.Context(), time.Now())
	defer cancel()
	err = stopCore(ctx, server, served)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "drain Core HTTP requests: context deadline exceeded")
	require.ErrorContains(t, err, "Serve")
	assert.NotContains(t, err.Error(), "Core Serve returned:")
	t.Log(err)
}
