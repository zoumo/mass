package core_test

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/pkg/core"
)

const (
	remoteComputerFixture = `remoteComputer:
  cua:
    relayURL: %s/proxy/cua/
    auth:
      mode: static
      adminTokenFile: ./relay-admin.token
      accessTokenFile: ./relay-access.token
`
	relayAdminFixture  = "fixture-relay-administrator"
	relayAccessFixture = "fixture-relay-machine-access"
	legacyRoleMCPPath  = "/apis/core/v1/mcp"
)

func remoteComputerFixtureFiles(t *testing.T, f *fixture) {
	t.Helper()
	write(t, filepath.Join(f.dir, "relay-admin.token"), relayAdminFixture+"\n")
	write(t, filepath.Join(f.dir, "relay-access.token"), relayAccessFixture+"\n")
}

func writeTestCA(t *testing.T, f *fixture, certificate *x509.Certificate) {
	t.Helper()
	write(t, filepath.Join(f.dir, "relay-ca.pem"),
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})))
}

func TestRemoteComputerConfig(t *testing.T) {
	f := fixtureAt(t)
	remoteComputerFixtureFiles(t, f)
	base, err := os.ReadFile(f.config)
	require.NoError(t, err)
	loaders := map[string]func(string) (core.Config, error){
		"standalone": func(addition string) (core.Config, error) {
			write(t, f.config, string(base)+addition)
			return core.LoadConfig(f.config)
		},
		"compose": func(addition string) (core.Config, error) {
			return core.LoadComposeConfig(f.config, strings.NewReader(string(base)+addition))
		},
	}
	relay := httptest.NewTLSServer(http.NotFoundHandler())
	defer relay.Close()
	writeTestCA(t, f, relay.Certificate())
	config := fmt.Sprintf(remoteComputerFixture, relay.URL) + "    caFile: ./relay-ca.pem\n"
	for name, load := range loaders {
		t.Run(name, func(t *testing.T) {
			c, err := load("")
			require.NoError(t, err)
			require.Nil(t, c.RemoteComputer)
			c, err = load(config)
			require.NoError(t, err)
			require.Equal(t, &core.RemoteComputerConfig{CUA: core.CUAConfig{
				RelayURL: relay.URL + "/proxy/cua/", CAFile: filepath.Join(f.dir, "relay-ca.pem"),
				Auth: core.CUAAuthConfig{
					Mode: "static", AdminTokenFile: filepath.Join(f.dir, "relay-admin.token"),
					AccessTokenFile: filepath.Join(f.dir, "relay-access.token"),
				},
			}}, c.RemoteComputer)
			for _, tc := range []struct{ input, message string }{
				{"remoteComputer: null\n", "remoteComputer must be a mapping"},
				{"remoteComputer: {other: {}}\n", "unknown field"},
				{"remoteComputer: {cua: null}\n", "cua must be a mapping"},
				{"remoteComputer: {cua: {command: ./cua-mcp, configFile: ./cua.yaml}}\n", "in place of command and configFile"},
				{strings.Replace(config, "mode: static", "mode: account", 1), "mode must be static"},
				{strings.Replace(config, "mode: static", "mode: mock", 1), "mode must be static"},
				{strings.Replace(config, "mode: static", "mode: 5", 1), "auth.mode must be a nonempty string"},
				{strings.Replace(config, "      mode: static\n", "", 1), "auth.mode must be a nonempty string"},
				{strings.Replace(config, "mode: static", "mode: static\n      Mode: account", 1), "duplicate field"},
				{strings.Replace(config, "      accessTokenFile: ./relay-access.token\n", "", 1), "auth.accessTokenFile"},
				{strings.Replace(config, "./relay-admin.token", "./missing.token", 1), "auth.adminTokenFile"},
				{strings.Replace(config, "caFile: ./relay-ca.pem", "caFile: ./relay-admin.token", 1), "no PEM certificate"},
				{strings.Replace(config, "caFile: ./relay-ca.pem", "caFile: null", 1), "caFile must be a nonempty string"},
				{strings.Replace(config, relay.URL, "http://relay.example", 1), "HTTPS outside loopback"},
				{strings.Replace(config, "/cua/", "/cua/?secret=ignored", 1), "without credentials, a query, or a fragment"},
				{strings.Replace(config, "relayURL:", "command:", 1), "in place of command and configFile"},
				{config + strings.ReplaceAll(config, "remoteComputer", "RemoteComputer"), "duplicate remoteComputer"},
			} {
				_, err := load(tc.input)
				var configErr *core.Error
				require.ErrorAs(t, err, &configErr, "input %q", tc.input)
				require.Equal(t, "invalid_argument", configErr.Code)
				require.ErrorContains(t, err, tc.message)
			}
			tokenPath := filepath.Join(f.dir, "relay-access.token")
			require.NoError(t, os.Chmod(tokenPath, 0o644))
			_, err = load(config)
			require.ErrorContains(t, err, "owner-only permissions")
			require.NoError(t, os.Chmod(tokenPath, 0o600))
		})
	}
}

func readRemoteComputerSession(t *testing.T, massd *client.Client, binding core.SessionBinding, f *fixture, endpoint string) resource.Session {
	t.Helper()
	var session resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &session))
	require.Equal(t, binding.SessionUID, session.Metadata.UID)
	require.Equal(t, &runtime.SessionFeatures{AgentQuestions: new(false), RestrictLocalTools: new(true)}, session.Spec.Features)
	require.Equal(t, session.Spec.Features, session.Status.EffectiveFeatures)
	require.NotNil(t, session.Spec.MCPServers)
	servers := *session.Spec.MCPServers
	require.NotEmpty(t, servers)
	headers := []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{
		FileKeyRef: &mcp.FileKeyRef{Path: testCapabilityPath(f, binding), Key: "AUTHORIZATION"},
	}}}
	require.Equal(t, runtime.MCPServer{
		Name: "superagent", Type: runtime.MCPTransportHTTP, URL: endpoint + "/apis/mcp/core_tools", Headers: headers,
	}, servers[0])
	if binding.Role == "router" {
		require.Len(t, servers, 1)
		return session
	}
	require.Len(t, servers, 2)
	require.Equal(t, runtime.MCPServer{
		Name: "cua-mcp", Type: runtime.MCPTransportHTTP, URL: endpoint + "/apis/mcp/cua", Headers: headers,
	}, servers[1])
	return session
}

func TestRemoteComputerRoleSessionsAndReplacement(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, operator := eventFixture(t, endpoint)
	remoteComputerFixtureFiles(t, f)
	file, err := os.ReadFile(f.config)
	require.NoError(t, err)

	// Initialize the Router binding with the old config. Core has never sent a
	// create for it, so the first process can adopt the new config in place.
	c, err := core.LoadConfig(f.config)
	require.NoError(t, err)
	store, err := core.OpenStore(c, core.TelemetryOptions{})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	db, err := sql.Open("sqlite", filepath.Join(f.data, "core.sqlite"))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET spec=json_set(spec,'$.mcpServers[0].url',
		replace(json_extract(spec,'$.mcpServers[0].url'),'/apis/mcp/core_tools',?)) WHERE role='router'`, legacyRoleMCPPath)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	config := string(file) + fmt.Sprintf(remoteComputerFixture, "http://127.0.0.1:1")
	write(t, f.config, config)
	p := f.start()
	routerBinding := waitBinding(t, p, "router", "", "ready")
	require.Equal(t, 1, routerBinding.Generation)
	status, _ := request(t, http.MethodPost, p.endpoint, legacyRoleMCPPath, roleToken(t, f, routerBinding), nil)
	require.Equal(t, http.StatusNotFound, status)
	readRemoteComputerSession(t, massd, routerBinding, f, p.endpoint)
	router := startRoleMCP(t, f, routerBinding)
	topicBinding, _ := nativeWorkTopic(t, f, p, peer, router, "remote-computer")
	originalTopicSession := readRemoteComputerSession(t, massd, topicBinding, f, p.endpoint)
	topic := startRoleMCP(t, f, topicBinding)
	require.Len(t, queryTemplates(t, topic), 2)

	for _, model := range []core.ExecutionProfile{issueModel, reviewModel} {
		request := issueInput(f.dir, "make-remote-"+model.Model)
		request.RuntimeRef, request.Model, request.Start = model.RuntimeRef, model.Model, true
		work := mcpWork[core.WorkReceipt](t, topic, "create_issue", request)
		require.NotNil(t, work.SessionBinding)
		binding := waitBinding(t, p, "issue", work.SessionBinding.ID, "ready")
		readRemoteComputerSession(t, massd, binding, f, p.endpoint)
		call := peer.next(t, "turn/start")
		require.Equal(t, binding.SessionID, call.session)
		call.accept()
		waitWorkEvent(t, p, binding.StartEventID, "sent")
	}

	var direct resource.Session
	require.NoError(t, massd.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "direct", Name: "remote-computer"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: f.dir}},
	}, &direct))
	require.Nil(t, direct.Spec.Features)
	require.Nil(t, direct.Spec.MCPServers)
	require.False(t, direct.Status.EffectiveFeatures.RestrictLocalToolsEnabled())

	p.stop(t, false)
	var closed resource.Session
	require.NoError(t, massd.CloseSession(t.Context(), resource.SessionRef{SessionID: topicBinding.SessionID}, &closed))
	require.Equal(t, "offline", string(closed.Status.State))
	p = f.start()
	restarted := waitBinding(t, p, "topic", topicBinding.OwnerID, "ready")
	require.Equal(t, topicBinding.SessionID, restarted.SessionID)
	require.Equal(t, topicBinding.SessionUID, restarted.SessionUID)
	resumedTopic := readRemoteComputerSession(t, massd, restarted, f, p.endpoint)
	require.Equal(t, originalTopicSession.Spec, resumedTopic.Spec)
	_, resumedByPeer := peer.resumeConfigs.Load(restarted.SessionID)
	require.True(t, resumedByPeer)
	p.stop(t, false)

	originalTopicSession = seedLegacyRoleSession(t, f, massd, topicBinding, originalTopicSession, func(spec *resource.SessionSpec) {
		command := filepath.Join(f.dir, "cua-mcp")
		require.NoError(t, os.WriteFile(command, []byte("#!/bin/sh\nexit 1\n"), 0o700))
		(*spec.MCPServers)[1] = runtime.MCPServer{
			Name: "cua-mcp", Type: runtime.MCPTransportStdio, Command: command,
			Args: []string{"--config", filepath.Join(f.dir, "legacy-cua.yaml")},
		}
	})
	topicBinding.SessionID = originalTopicSession.Status.SessionID
	topicBinding.SessionUID = originalTopicSession.Metadata.UID
	p = f.start()
	blocked := waitBinding(t, p, "topic", topicBinding.OwnerID, "blocked")
	require.Equal(t, topicBinding.ID, blocked.ID)
	require.Equal(t, "remote_computer_configuration_changed", blocked.LastError)
	require.Equal(t, routerBinding.SessionID, waitBinding(t, p, "router", "", "ready").SessionID)

	message := input("held-for-remote-replacement")
	message.Message.ThreadID, message.ReplyTarget = fixtureThreadID("held-for-remote-replacement"), nil
	source := submit(t, p, f, message)
	notice := peer.next(t, "turn/start")
	require.Equal(t, routerBinding.SessionID, notice.session)
	notice.answer <- nativeSubmitAnswer{complete: true}
	waitRouteStatus(t, p, source.EventID, "sent")
	route := newRoute("hold-for-remote-replacement", []string{source.MessageID}, f.dir)
	route.Targets[0].Create, route.Targets[0].TopicID = nil, topicBinding.OwnerID
	decision := mcpWork[core.RouteDecision](t, router, "route_messages", route)
	heldEvent := decision.Targets[0].EventIDs[source.MessageID]
	require.NotEmpty(t, heldEvent)
	require.Empty(t, waitWorkEvent(t, p, heldEvent, "pending").SentAt)
	peer.quiet(t, 200*time.Millisecond)

	operatorToken, err := os.ReadFile(operator)
	require.NoError(t, err)
	code, data := request(t, http.MethodPost, p.endpoint, fmt.Sprintf("/apis/core/v1/session-bindings/%s/recoveries", blocked.ID),
		strings.TrimSpace(string(operatorToken)), map[string]any{
			"operationId": "retry-before-replace", "mode": "retry", "reconciliation": "Checked tool configuration",
			"acceptPossibleDuplicate": true,
		})
	require.Equal(t, http.StatusConflict, code, "%s", data)
	require.Contains(t, string(data), "role MCP or remote computer configuration changed")

	recovery := recoveryFor("replace-remote-topic", "replace", blocked.ID)
	recovery.StopRuntime = true
	replaced := recoverRoleBinding(t, p, operator, recovery)
	require.NotEmpty(t, replaced.ReplacementSessionBindingID)
	fresh := waitBinding(t, p, "topic", topicBinding.OwnerID, "ready")
	require.Equal(t, replaced.ReplacementSessionBindingID, fresh.ID)
	require.NotEqual(t, topicBinding.SessionID, fresh.SessionID)
	readRemoteComputerSession(t, massd, fresh, f, p.endpoint)
	resumed := peer.next(t, "turn/start")
	require.Equal(t, fresh.SessionID, resumed.session)
	batch := decodeInternalBatch(t, resumed)
	require.True(t, slices.ContainsFunc(batch, func(event internalEvent) bool { return event.ID == heldEvent }))
	resumed.answer <- nativeSubmitAnswer{complete: true}
	require.NotEmpty(t, waitWorkEvent(t, p, heldEvent, "sent").SentAt)
	recoveryEvents := workEvents(t, p, "binding_recovered")
	require.Len(t, recoveryEvents, 1)
	recoveryID := recoveryEvents[0].ID
	if !slices.ContainsFunc(batch, func(event internalEvent) bool { return event.ID == recoveryID }) {
		next := peer.next(t, "turn/start")
		require.Equal(t, fresh.SessionID, next.session)
		decodeInternalBatch(t, next, recoveryID)
		next.answer <- nativeSubmitAnswer{complete: true}
	}
	waitWorkEvent(t, p, recoveryID, "sent")
	var previous resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: topicBinding.SessionID}, &previous))
	require.Equal(t, "offline", string(previous.Status.State))
	require.Equal(t, originalTopicSession.Spec, previous.Spec)
}

// Seed the original spec and identity together. MASS creates a real Session
// with the older wire configuration while the test uses a controlled native peer.
func seedLegacyRoleSession(t *testing.T, f *fixture, massd *client.Client, binding core.SessionBinding, original resource.Session, edit func(*resource.SessionSpec)) resource.Session {
	t.Helper()
	spec := original.Spec
	edit(&spec)
	var legacy resource.Session
	require.NoError(t, massd.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: binding.Namespace, Name: binding.Name + "-legacy"},
		Spec:     spec,
	}, &legacy))
	body, err := json.Marshal(spec)
	require.NoError(t, err)
	db, err := sql.Open("sqlite", filepath.Join(f.data, "core.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET spec=?,body=json_set(body,
		'$.name',?,'$.sessionId',?,'$.sessionUid',?) WHERE id=?`,
		body, legacy.Metadata.Name, legacy.Status.SessionID, legacy.Metadata.UID, binding.ID)
	require.NoError(t, err)
	return legacy
}

func TestLegacyBusinessMCPRouterReplacement(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, operator := eventFixture(t, endpoint)
	p := f.start()
	router := waitBinding(t, p, "router", "", "ready")
	var original resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: router.SessionID}, &original))
	p.stop(t, false)

	legacy := seedLegacyRoleSession(t, f, massd, router, original, func(spec *resource.SessionSpec) {
		(*spec.MCPServers)[0].URL = p.endpoint + legacyRoleMCPPath
	})
	p = f.start()
	blocked := waitBinding(t, p, "router", "", "blocked")
	require.Equal(t, router.ID, blocked.ID)
	require.Equal(t, legacy.Status.SessionID, blocked.SessionID)
	require.Equal(t, "remote_computer_configuration_changed", blocked.LastError)

	source := submit(t, p, f, input("router-awaiting-mcp-replacement"))
	require.Empty(t, waitWorkEvent(t, p, source.EventID, "pending").SentAt)
	peer.quiet(t, 100*time.Millisecond)
	recovery := recoveryFor("replace-legacy-router", "replace", blocked.ID)
	recovery.StopRuntime = true
	replaced := recoverRoleBinding(t, p, operator, recovery)
	fresh := waitBinding(t, p, "router", "", "ready")
	require.Equal(t, replaced.ReplacementSessionBindingID, fresh.ID)
	require.Equal(t, blocked.Generation+1, fresh.Generation)
	require.NotEqual(t, legacy.Metadata.UID, fresh.SessionUID)
	var current resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: fresh.SessionID}, &current))
	require.Len(t, *current.Spec.MCPServers, 1)
	require.Equal(t, p.endpoint+"/apis/mcp/core_tools", (*current.Spec.MCPServers)[0].URL)
	next := peer.next(t, "turn/start")
	require.Equal(t, fresh.SessionID, next.session)
	events := decodeInternalBatch(t, next, source.EventID)
	next.answer <- nativeSubmitAnswer{complete: true}
	waitRouteStatus(t, p, source.EventID, "sent")
	recoveries := workEvents(t, p, "binding_recovered")
	require.Len(t, recoveries, 1)
	if !slices.ContainsFunc(events, func(event internalEvent) bool { return event.ID == recoveries[0].ID }) {
		note := peer.next(t, "turn/start")
		require.Equal(t, fresh.SessionID, note.session)
		decodeInternalBatch(t, note, recoveries[0].ID)
		note.answer <- nativeSubmitAnswer{complete: true}
	}
	waitWorkEvent(t, p, recoveries[0].ID, "sent")
	var old resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: legacy.Status.SessionID}, &old))
	require.Equal(t, "offline", string(old.Status.State))
	require.Equal(t, legacy.Spec, old.Spec)
}

func TestRemoteComputerHTTPDirectory(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := eventFixture(t, endpoint)
	remoteComputerFixtureFiles(t, f)
	var upstream atomic.Int32
	relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-target" {
			t.Error("Core followed the Relay directory redirect")
			http.Error(w, "redirect target", http.StatusTeapot)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/proxy/cua/relay/v1/machines" {
			t.Errorf("unexpected directory request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || auth[0] != "Bearer "+relayAdminFixture {
			t.Error("directory request did not carry exactly the administrator credential")
			http.Error(w, "bad authorization", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch upstream.Load() {
		case 0:
			_, _ = w.Write([]byte(`[]`))
		case 1:
			_, _ = w.Write([]byte(`[{"id":"machine-02"},{"id":"machine-01","name":"Online One","url":"https://private-relay/m/machine-01"}]`))
		case 2:
			_, _ = w.Write([]byte(`[{"id":"machine-02","name":"name ` + relayAccessFixture + `"}]`))
		case 3:
			http.Error(w, relayAdminFixture, http.StatusUnauthorized)
		case 4:
			http.Error(w, relayAccessFixture, http.StatusServiceUnavailable)
		case 5:
			http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
		default:
			_, _ = w.Write([]byte(`null`))
		}
	}))
	defer relay.Close()
	writeTestCA(t, f, relay.Certificate())
	file, err := os.ReadFile(f.config)
	require.NoError(t, err)
	write(t, f.config, string(file)+fmt.Sprintf(remoteComputerFixture, relay.URL)+"    caFile: ./relay-ca.pem\n")
	p := f.start()
	router := waitBinding(t, p, "router", "", "ready")
	topic, _ := nativeWorkTopic(t, f, p, peer, startRoleMCP(t, f, router), "cua-directory")
	cuaToken := roleToken(t, f, topic)
	requestCUA := func(method, session, payload string) (http.Header, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, p.endpoint+"/apis/mcp/cua", strings.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+cuaToken)
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Less(t, response.StatusCode, 300, "%s", body)
		return response.Header, body
	}
	headers, _ := requestCUA(http.MethodPost, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	session := headers.Get("Mcp-Session-Id")
	require.NotEmpty(t, session)
	requestCUA(http.MethodPost, session, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	_, tools := requestCUA(http.MethodPost, session, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	require.Contains(t, string(tools), "list_computers")
	const toolCall = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_computers","arguments":{}}}`
	for _, tc := range []struct {
		state int32
		want  string
		fail  bool
	}{
		{0, `{"computers":[]}`, false},
		{1, `{"computers":[{"computer_id":"machine-01","name":"Online One","online":true},{"computer_id":"machine-02","online":true}]}`, false},
		{2, `{"computers":[{"computer_id":"machine-02","name":"name [redacted]","online":true}]}`, false},
		{3, "rejected the administrator credential", true},
		{4, "cannot reach the Relay directory (HTTP 503)", true},
		{5, "returned a redirect", true},
		{6, "invalid machine directory", true},
	} {
		upstream.Store(tc.state)
		_, body := requestCUA(http.MethodPost, session, toolCall)
		var response struct {
			Result struct {
				Structured json.RawMessage `json:"structuredContent"`
				IsError    bool            `json:"isError"`
			}
		}
		require.NoError(t, json.Unmarshal(body, &response))
		require.Equal(t, tc.fail, response.Result.IsError, "%s", body)
		if tc.fail {
			require.Contains(t, string(body), tc.want)
		} else {
			require.JSONEq(t, tc.want, string(response.Result.Structured))
		}
		for _, private := range []string{relayAdminFixture, relayAccessFixture, "private-relay", relay.URL} {
			require.NotContains(t, string(body), private)
		}
	}
	_, rejected := requestCUA(http.MethodPost, session, strings.Replace(toolCall, `"arguments":{}`, `"arguments":{"relayURL":"https://ignored.test"}`, 1))
	require.Contains(t, string(rejected), "unexpected additional properties")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint+"/apis/mcp/cua", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+cuaToken)
	req.Header.Set("Mcp-Session-Id", session)
	stream, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer stream.Body.Close()
	require.Equal(t, http.StatusOK, stream.StatusCode)
	p.stop(t, false)
	_, err = io.Copy(io.Discard, stream.Body)
	require.NoError(t, err)
}
