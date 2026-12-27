package supervisor

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCoreRouteStreamsUntilGenerationRetires(t *testing.T) {
	received := make(chan [4]string, 1)
	canceled := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		received <- [4]string{request.Host, request.Header.Get("Authorization"), request.Header.Get("Origin"), request.URL.RequestURI()}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, `{"kind":"frame"}`)
		_ = http.NewResponseController(w).Flush()
		<-request.Context().Done()
		close(canceled)
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	require.NoError(t, err)
	route := newCoreRoute(t.Context(), target, make(chan struct{}))
	front := httptest.NewServer(&service{route: route})
	defer front.Close()
	defer route.close()

	const path = "/apis/core/v1/session-bindings/route%2Fexample/chat/live?after=seq%2F1"
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL+path, http.NoBody)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer role-fixture")
	request.Header.Set("Origin", front.URL)
	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "application/x-ndjson", response.Header.Get("Content-Type"))
	line, err := bufio.NewReader(response.Body).ReadString('\n')
	require.NoError(t, err)
	require.JSONEq(t, `{"kind":"frame"}`, line)
	require.Equal(t, [4]string{strings.TrimPrefix(front.URL, "http://"), "Bearer role-fixture", front.URL, path}, <-received)
	route.close()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("retired Core generation kept the upstream stream open")
	}
}

func TestCoreRetryBounds(t *testing.T) {
	noJitter := func(time.Duration) time.Duration { return 0 }
	maxJitter := func(window time.Duration) time.Duration { return window - 1 }
	require.Equal(t, 250*time.Millisecond, retryDelay(0, noJitter))
	require.Equal(t, 500*time.Millisecond, retryDelay(1, noJitter))
	require.Equal(t, 16*time.Second, retryDelay(6, noJitter))
	require.Equal(t, 32*time.Second-time.Nanosecond, retryDelay(100, maxJitter))
}

func TestStartupBudgetExpiresBeforeTimerNotification(t *testing.T) {
	ctx := elapsedStartupContext{Context: t.Context()}
	require.NoError(t, ctx.Err())
	require.True(t, startupBudgetExpired(ctx))
}

type elapsedStartupContext struct{ context.Context }

func (elapsedStartupContext) Deadline() (time.Time, bool) { return time.Now().Add(-time.Second), true }

func TestStartupEndpointDistinguishesMASSFailureFromDeadline(t *testing.T) {
	_, err := startupEndpoint(`{"status":"startup_timeout","generation":"fixture"}`, "fixture")
	require.ErrorIs(t, err, errStartupTimeout)
	_, err = startupEndpoint(`{"status":"massd_unavailable","generation":"fixture"}`, "fixture")
	require.ErrorIs(t, err, errMassdUnavailable)
	_, err = startupEndpoint(`{"status":"startup_timeout","generation":"old"}`, "fixture")
	require.Error(t, err)
	require.NotErrorIs(t, err, errStartupTimeout)
}
