package core_test

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestReadAllowedHostsHTTP(t *testing.T) {
	const allowed = "observer.example.com:5970"
	const allowedIPv4 = "192.0.2.10:5970"
	const allowedIPv6 = "[2001:db8::10]:5970"
	const readPath = "/apis/core/v1/threads"
	f := corefixture.New(t)
	base, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	c := &http.Client{Timeout: 3 * time.Second}
	requestStatus := func(t *testing.T, p *corefixture.Process, method, path, host, origin, fetchSite string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, p.Endpoint+path, http.NoBody)
		require.NoError(t, err)
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if fetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		res, err := c.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		return res.StatusCode
	}

	defaultServer := f.Start()
	require.Equal(t, http.StatusOK, requestStatus(t, defaultServer, http.MethodGet, readPath, "", "", ""))
	require.Equal(t, http.StatusForbidden, requestStatus(t, defaultServer, http.MethodGet, readPath, allowed, "", ""))
	defaultServer.Stop(t, false)

	corefixture.WriteFile(t, f.Config, string(base)+"readAllowedHosts: ["+allowed+", "+allowedIPv4+", '"+allowedIPv6+"']\n")
	p := f.Start()
	for _, tc := range []struct {
		name, method, path, host, origin, fetchSite string
		want                                        int
	}{
		{name: "allowed GET", method: http.MethodGet, path: readPath, host: allowed, origin: "http://" + allowed, fetchSite: "same-origin", want: http.StatusOK},
		{name: "allowed IPv4 GET", method: http.MethodGet, path: readPath, host: allowedIPv4, want: http.StatusOK},
		{name: "allowed IPv6 GET", method: http.MethodGet, path: readPath, host: allowedIPv6, want: http.StatusOK},
		{name: "allowed HEAD", method: http.MethodHead, path: readPath, host: allowed, want: http.StatusOK},
		{name: "allowed Core read", method: http.MethodGet, path: "/apis/core/v1/issues", host: allowed, origin: "http://" + allowed, fetchSite: "same-origin", want: http.StatusOK},
		{name: "operator evidence requires the direct Core host", method: http.MethodGet, path: "/apis/core/v1/session-bindings/example/runtime-evidence", host: allowed, want: http.StatusForbidden},
		{name: "numeric GET", method: http.MethodGet, path: readPath, want: http.StatusOK},
		{name: "numeric POST", method: http.MethodPost, path: readPath, want: http.StatusMethodNotAllowed},
		{name: "allowed host POST", method: http.MethodPost, path: readPath, host: allowed, want: http.StatusForbidden},
		{name: "allowed host MCP", method: http.MethodPost, path: "/apis/mcp/router", host: allowed, want: http.StatusForbidden},
		{name: "allowed host channel", method: http.MethodPost, path: "/apis/core/v1/trigger-messages", host: allowed, want: http.StatusForbidden},
		{name: "allowed host telemetry", method: http.MethodPost, path: "/apis/core/v1/telemetry/traces", host: allowed, want: http.StatusForbidden},
		{name: "allowed host unrelated GET", method: http.MethodGet, path: "/", host: allowed, want: http.StatusForbidden},
		{name: "host prefix", method: http.MethodGet, path: readPath, host: "other." + allowed, want: http.StatusForbidden},
		{name: "missing port", method: http.MethodGet, path: readPath, host: strings.TrimSuffix(allowed, ":5970"), want: http.StatusForbidden},
		{name: "foreign Origin", method: http.MethodGet, path: readPath, host: allowed, origin: p.Endpoint, want: http.StatusForbidden},
		{name: "cross-site", method: http.MethodGet, path: readPath, host: allowed, fetchSite: "cross-site", want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, requestStatus(t, p, tc.method, tc.path, tc.host, tc.origin, tc.fetchSite))
		})
	}
	for _, path := range []string{"/observer", "/observer/", "/observer/assets/missing.js"} {
		numericStatus := requestStatus(t, p, http.MethodGet, path, "", "", "")
		require.Equal(t, http.StatusNotFound, numericStatus)
		require.Equal(t, http.StatusForbidden, requestStatus(t, p, http.MethodGet, path, allowed, "", ""))
	}
}
