package core_test

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestStandaloneMASSOperatorAccess(t *testing.T) {
	// Go's default TLS roots can only be set once per process.
	if os.Getenv("MASS_TEST_ISOLATED_TLS_ROOTS") != "1" {
		command := corefixture.Command(t.Context(), os.Args[0], "-test.run=^TestStandaloneMASSOperatorAccess$")
		command.Env = append(command.Env, "MASS_TEST_ISOLATED_TLS_ROOTS=1", "GODEBUG="+os.Getenv("GODEBUG")+",x509usefallbackroots=1")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	peer := newNativeSubmitPeer(t)
	relay := corefixture.BuildCodexRelay(t)
	f, operator := corefixture.EventFixture(t, "ws://127.0.0.1:1")
	saved, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	config := strings.Replace(string(saved), "massd:\n  endpoint: ws://127.0.0.1:1\n", "", 1)
	data := filepath.Join(f.Dir, "standalone-mass")
	endpoint, rpc, token, stopMASS := startStandaloneMassd(t, corefixture.BuildMASSD(t), data)
	peer.mass = rpc
	createNativeRuntime(t, rpc, relay, peer.listener.Addr().String())
	corefixture.WriteFile(t, filepath.Join(f.Dir, "external.token"), token)
	corefixture.WriteFile(t, f.Config, config+"massd:\n  endpoint: "+endpoint+"\n  tokenFile: ./external.token\n")
	massEndpoint := strings.TrimSuffix(endpoint, "/jsonrpc")
	httpEndpoint := "http" + strings.TrimPrefix(massEndpoint, "ws")
	gate := t.TempDir()
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE=internal_event_before_settlement", "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	for path, state := range map[string]string{"/livez": "alive", "/readyz": "ready"} {
		probeStatus, body := corefixture.Request(t, http.MethodGet, httpEndpoint, path, "", nil)
		require.Equal(t, http.StatusOK, probeStatus, string(body))
		require.JSONEq(t, `{"status":"`+state+`"}`, string(body))
	}

	admin, err := coreserver.ReadOperatorToken(operator)
	require.NoError(t, err)
	dial := &websocket.Dialer{HandshakeTimeout: time.Second}
	for _, credential := range []string{"", f.Token, admin, corefixture.RoleToken(t, f, router)} {
		checkMassdUpgrade(t, dial, massEndpoint, credential, "", "", http.StatusUnauthorized)
	}
	checkMassdUpgrade(t, dial, massEndpoint, token, "", "foreign.example.test", http.StatusSwitchingProtocols)
	checkMassdUpgrade(t, dial, massEndpoint, token, "http://foreign.example.test", "", http.StatusForbidden)
	checkMassdUpgrade(t, dial, massEndpoint, token, "http://foreign.example.test", "foreign.example.test", http.StatusForbidden)
	checkMassdUpgrade(t, dial, "ws"+strings.TrimPrefix(p.Endpoint, "http")+"/massd", token, "", "", http.StatusNotFound)
	checkMassdUpgrade(t, dial, "ws"+strings.TrimPrefix(p.Endpoint, "http")+"/apis/massd", token, "", "", http.StatusNotFound)
	status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/massd/rpc", token, nil)
	require.Equal(t, http.StatusNotFound, status)
	checkMassctlSession(t, massEndpoint, token, router)

	wss, roots := startMASSProxy(t, httpEndpoint)
	x509.SetFallbackRoots(roots)
	tlsDial := &websocket.Dialer{HandshakeTimeout: time.Second}
	checkMassdUpgrade(t, tlsDial, wss, token, "", "", http.StatusSwitchingProtocols)
	checkMassdUpgrade(t, tlsDial, wss, token, "https://foreign.example.test", "", http.StatusForbidden)

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	ref := resource.SessionRef{Namespace: router.Namespace, Name: router.Name}
	healthy := standaloneMASSClient(t, wss, token, 32)
	slow := standaloneMASSClient(t, wss, token, 1)
	healthySubscription, err := healthy.Subscribe(ctx, ref)
	require.NoError(t, err)
	slowSubscription, err := slow.Subscribe(ctx, ref)
	require.NoError(t, err)

	preview := "/apis/core/v1/session-bindings/" + router.ID
	previewCtx, cancelPreview := context.WithCancel(ctx)
	defer cancelPreview()
	req, err := http.NewRequestWithContext(previewCtx, http.MethodGet, p.Endpoint+preview+"/live", http.NoBody)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	frames := bufio.NewScanner(response.Body)
	require.True(t, frames.Scan(), "%v", frames.Err())
	require.JSONEq(t, `{"kind":"connected"}`, frames.Text())

	submitted := corefixture.TriggerInput("standalone-mass-router")
	submitted.Message.Content[0].Text.Text += " " + token
	receipt := corefixture.SubmitTriggerInput(t, p, f, submitted)
	status, observed := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/trigger-messages", "", nil)
	require.Equal(t, http.StatusOK, status)
	require.NotContains(t, string(observed), token)
	require.Contains(t, string(observed), "[redacted]")
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, router.SessionID), call.session)
	decodeInternalBatch(t, call, receipt.EventID)
	const final = "message through the independent MASS endpoint"
	call.answer <- nativeSubmitAnswer{workID: "standalone-mass", complete: true, final: final}
	waitWorkGate(t, gate, "internal_event_before_settlement")
	require.Eventually(t, func() bool { return slowSubscription.Err() != nil }, 5*time.Second, 10*time.Millisecond)
	requireMASSSubscriptionError(t, ctx, slowSubscription, "resource_exhausted", "slow_subscriber")
	for {
		event, err := healthySubscription.Next(ctx)
		require.NoError(t, err)
		require.Equal(t, router.Namespace+"/"+router.Name, event.SessionID)
		if message, ok := event.Payload().(events.AgentMessage); ok && len(message.Content) > 0 {
			require.NotNil(t, event.Agent)
			require.Equal(t, router.SessionID, event.Agent.SessionID)
			require.Equal(t, events.Text(final), message.Content[0])
			break
		}
	}
	var found rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&found)(slow.GetSessionV7(ctx, ref)))
	require.Equal(t, router.Namespace+"/"+router.Name, found.Metadata.Namespace+"/"+found.Metadata.Name)
	require.True(t, frames.Scan(), "%v", frames.Err())
	var frame struct{ Kind string }
	require.NoError(t, json.Unmarshal(frames.Bytes(), &frame))
	require.Contains(t, []string{"preview", "history_changed"}, frame.Kind)
	cancelPreview()

	require.NoError(t, p.Cmd.Process.Signal(syscall.SIGTERM))
	dialer := net.Dialer{Timeout: 100 * time.Millisecond}
	require.Eventually(t, func() bool {
		conn, err := dialer.DialContext(ctx, "tcp", strings.TrimPrefix(p.Endpoint, "http://"))
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	}, 5*time.Second, 25*time.Millisecond)
	corefixture.WriteFile(t, filepath.Join(gate, "release"), "released")
	p.WaitStopped(t, false)
	waitInternalEvent(t, f, receipt.EventID, "sent")
	checkMassdUpgrade(t, tlsDial, wss, token, "", "", http.StatusSwitchingProtocols)
	var afterCoreExit rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&afterCoreExit)(healthy.GetSessionV7(ctx, ref)))
	require.Equal(t, router.Namespace+"/"+router.Name, afterCoreExit.Metadata.Namespace+"/"+afterCoreExit.Metadata.Name)
	stopMASS()
	requireMASSSubscriptionError(t, ctx, healthySubscription, "unavailable", "server_shutdown")
}

func TestStandaloneCoreOperatorViaDeploymentAddress(t *testing.T) {
	addresses, err := net.InterfaceAddrs()
	require.NoError(t, err)
	var host string
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err == nil && ip.To4() != nil && !ip.IsLoopback() && ip.IsGlobalUnicast() {
			host = ip.String()
			break
		}
	}
	if host == "" {
		t.Skip("no non-loopback IPv4 interface available")
	}
	f, operatorFile := corefixture.EventFixture(t, "ws://127.0.0.1:1")
	config, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	operatorToken, err := coreserver.ReadOperatorToken(operatorFile)
	require.NoError(t, err)
	beforeListen, listenAndRest, _ := strings.Cut(string(config), "listen: ")
	_, afterListen, _ := strings.Cut(listenAndRest, "\n")
	deploymentConfig := beforeListen + "listen: " + net.JoinHostPort(host, "0") + "\nexternalURL: https://core.example.test\n" + afterListen
	corefixture.WriteFile(t, f.Config, strings.Replace(deploymentConfig, "massd:\n  endpoint: ws://127.0.0.1:1\n", "", 1))
	p := f.Start()
	endpoint, err := url.Parse(p.Endpoint)
	require.NoError(t, err)
	require.Equal(t, host, endpoint.Hostname())

	directTransport := &http.Transport{}
	t.Cleanup(directTransport.CloseIdleConnections)
	httpClient := &http.Client{Transport: directTransport, Timeout: 3 * time.Second}
	for _, tc := range []struct {
		token, host, origin, fetchSite string
		status                         int
	}{
		{token: operatorToken, status: http.StatusOK},
		{status: http.StatusUnauthorized},
		{token: f.Token, status: http.StatusUnauthorized},
		{token: operatorToken, host: "foreign.example.test", status: http.StatusForbidden},
		{token: operatorToken, origin: p.Endpoint, status: http.StatusForbidden},
		{token: operatorToken, fetchSite: "same-origin", status: http.StatusForbidden},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.Endpoint+"/apis/core/v1/scheduled-tasks", http.NoBody)
		require.NoError(t, err)
		req.Host = tc.host
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.fetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
		}
		res, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, tc.status, res.StatusCode)
	}
	command := corefixture.Command(t.Context(), corefixture.BuildCoreWithGates(t), "scheduled-tasks", "--endpoint", p.Endpoint, "--operator-token-file", operatorFile, "list")
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.JSONEq(t, `{"items":[]}`, string(output))
}

func checkMassctlSession(t *testing.T, endpoint, token string, binding sessionpkg.SessionBinding) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "massctl")
	if shared := testpeer.SharedBinary("mass-integration/massctl"); shared != "" {
		require.NoError(t, testpeer.InstallBinary(shared, bin))
	} else {
		build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "github.com/zoumo/mass/cmd/massctl")
		build.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
		log, err := build.CombinedOutput()
		require.NoError(t, err, "%s", log)
	}
	for _, base := range []string{endpoint, endpoint + "/"} {
		command := exec.CommandContext(t.Context(), bin, "--timeout", "5s", "--url", base, "-o", "json", "session", "get", binding.SessionID)
		command.Env = []string{"MASS_TOKEN=" + token}
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		var found rpcwire.SessionV7
		require.NoError(t, json.Unmarshal(output, &found))
		require.Equal(t, binding.SessionID, found.Status.Agent.SessionID)
		require.Equal(t, binding.Namespace+"/"+binding.Name, found.Metadata.Namespace+"/"+found.Metadata.Name)
	}
}

func checkMassdUpgrade(t *testing.T, dial *websocket.Dialer, base, token, origin, host string, status int) {
	t.Helper()
	header := make(http.Header)
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		header.Set("Origin", origin)
	}
	if host != "" {
		header.Set("Host", host)
	}
	conn, response, err := dial.DialContext(t.Context(), base+"/jsonrpc", header)
	if conn != nil {
		defer conn.Close()
	}
	if status == http.StatusSwitchingProtocols {
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, err, websocket.ErrBadHandshake)
	}
	require.NotNil(t, response)
	defer response.Body.Close()
	require.Equal(t, status, response.StatusCode)
}

func startMASSProxy(t *testing.T, endpoint string) (string, *x509.CertPool) {
	t.Helper()
	target, err := url.Parse(endpoint)
	require.NoError(t, err)
	routes := http.NewServeMux()
	routes.Handle("/", &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Host = target.Host
	}})
	proxy := httptest.NewTLSServer(routes)
	t.Cleanup(proxy.Close)
	roots := x509.NewCertPool()
	roots.AddCert(proxy.Certificate())
	return "wss" + strings.TrimPrefix(proxy.URL, "https"), roots
}

func standaloneMASSClient(t *testing.T, endpoint, token string, queue int) *client.Client {
	t.Helper()
	c, err := client.New(endpoint, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: queue})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	return c
}

func requireMASSSubscriptionError(t *testing.T, ctx context.Context, subscription *client.Subscription, code, reason string) {
	t.Helper()
	for {
		_, err := subscription.Next(ctx)
		if err != nil {
			var terminal *runtime.OperationError
			require.ErrorAs(t, err, &terminal)
			require.Equal(t, code, terminal.Code)
			require.Equal(t, reason, terminal.Reason)
			return
		}
	}
}
