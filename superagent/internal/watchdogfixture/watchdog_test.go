package watchdogfixture

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestCoreCleanupReportsHTTPDrainTimeout(t *testing.T) {
	config, server, served := startCore(t, true)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		require.NoError(t, server.Shutdown(ctx))
	})
	token, err := core.ReadOperatorToken(config.AdminTokenPath())
	require.NoError(t, err)

	address := strings.TrimPrefix(server.Endpoint(), "http://")
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp", address)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = fmt.Fprintf(conn, "POST %s/scheduled-tasks HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n", core.APIPrefix, address, token)
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusContinue, response.StatusCode)

	ctx, cancel := context.WithDeadline(t.Context(), time.Now())
	defer cancel()
	err = stopCore(ctx, server, served)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "drain Core HTTP requests: context deadline exceeded")
	require.ErrorContains(t, err, "Serve")
	t.Log(err)
}
