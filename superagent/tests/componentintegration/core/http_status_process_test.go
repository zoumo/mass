package core_test

import (
	"context"
	"encoding/json"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/superagent/core/pkg"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestStandaloneStatusProbes(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	require.Equal(t, "ws"+strings.TrimPrefix(p.Endpoint, "http")+"/apis/massd/jsonrpc", p.MASSDEndpoint)
	for path, outcome := range map[string]string{"/livez": "alive", "/readyz": "ready"} {
		status, body := corefixture.Request(t, http.MethodGet, p.Endpoint, path, "", nil)
		require.Equal(t, http.StatusOK, status)
		require.JSONEq(t, `{"status":"`+outcome+`"}`, string(body))
	}
	for _, path := range []string{"/livez", "/readyz", "/status"} {
		status, _ := corefixture.Request(t, http.MethodPost, p.Endpoint, path, "", nil)
		require.Equal(t, http.StatusMethodNotAllowed, status)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.Endpoint+path, http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Origin", "https://foreign.example.test")
		response, err := (&http.Client{Timeout: time.Second}).Do(req)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusForbidden, response.StatusCode)
	}
	require.Equal(t, "pending", checkStandaloneStackStatus(t, p, "ready", "ready").Router)
	for _, path := range []string{"/livez", "/readyz"} {
		status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/massd"+path, "", nil)
		require.Equal(t, http.StatusOK, status)
	}
}

func TestStandaloneStatusWithExternalMassd(t *testing.T) {
	token := strings.Repeat("e", 48)
	instance, err := massd.Start(t.Context(), massd.Options{
		DataDir: t.TempDir(), Transport: transport.Options{Token: token, WriteTimeout: time.Second},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, instance.Shutdown(ctx))
	})
	external := httptest.NewServer(instance.Handler())
	t.Cleanup(external.Close)
	endpoint := "ws" + strings.TrimPrefix(external.URL, "http")
	f, _ := corefixture.EventFixture(t, endpoint)
	tokenFile := filepath.Join(f.Dir, "massd.token")
	corefixture.WriteFile(t, tokenFile, token)
	config, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, strings.Replace(string(config), "  endpoint: "+endpoint+"\n", "  endpoint: "+endpoint+"\n  tokenFile: "+tokenFile+"\n", 1))

	p := f.Start()
	require.Empty(t, p.MASSDEndpoint)
	checkStandaloneStackStatus(t, p, "ready", "ready", token, endpoint, external.URL)
	for _, path := range []string{"/apis/massd/jsonrpc", "/apis/massd/livez", "/apis/massd/readyz"} {
		status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, path, token, nil)
		require.Equal(t, http.StatusNotFound, status)
	}

	external.Close()
	checkStandaloneStackStatus(t, p, "degraded", "unavailable", token, endpoint, external.URL)
	status, body := corefixture.Request(t, http.MethodGet, p.Endpoint, "/readyz", "", nil)
	require.Equal(t, http.StatusOK, status)
	require.JSONEq(t, `{"status":"ready"}`, string(body))
}

func checkStandaloneStackStatus(t *testing.T, p *corefixture.Process, overall, massState string, private ...string) core.CoreStatus {
	t.Helper()
	status, body := corefixture.Request(t, http.MethodGet, p.Endpoint, "/status", "", nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var got struct {
		Status   string                   `json:"status"`
		Core     core.CoreStatus          `json:"core"`
		Massd    corehttp.ComponentStatus `json:"massd"`
		Triggers corehttp.TriggerStatuses `json:"triggers"`
	}
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, overall, got.Status)
	require.Equal(t, "ready", got.Core.Status)
	require.NotNil(t, got.Core.ScheduledTaskStates)
	require.Equal(t, massState, got.Massd.Status)
	require.Equal(t, massState == "ready", got.Massd.ObservedAt != nil)
	require.Equal(t, "not_managed", got.Triggers.GitHub.Status)
	require.Equal(t, "not_managed", got.Triggers.DWS.Status)
	for _, text := range private {
		require.NotContains(t, string(body), text)
	}
	return got.Core
}
