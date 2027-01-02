package core_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func readRemoteComputerSession(t *testing.T, massd *client.Client, peer *nativeSubmitPeer, binding sessionpkg.SessionBinding, f *corefixture.Fixture, endpoint string) rpcwire.SessionV7 {
	t.Helper()
	var session rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&session)(massd.GetSessionV7(t.Context(), resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})))
	require.Equal(t, binding.Namespace+"/"+binding.Name, session.Metadata.Namespace+"/"+session.Metadata.Name)
	tools := &runtime.ToolOptions{Elicitation: new(false), RestrictLocal: new(true)}
	if binding.Role == "issue" {
		tools.DisableSubagents = new(true)
	}
	require.Equal(t, tools, session.Spec.Tools)
	require.Equal(t, &rpcwire.SessionToolsV7{RestrictLocal: true}, session.Status.EffectiveTools)
	config, ok := peer.nativeConfigs.Load(session.Status.Agent.SessionID)
	require.True(t, ok)
	expected := nativeSubmitConfig{
		Effort: binding.Config.Effort, Elicitation: new(false),
		ShellTool: new(false), ViewImage: new(false), ImageGeneration: new(false),
	}
	if binding.Role == "issue" {
		expected.MultiAgent, expected.MultiAgentV2 = new(false), new(false)
	}
	require.Equal(t, expected, config)
	require.NotNil(t, session.Spec.MCPServers)
	servers := *session.Spec.MCPServers
	require.NotEmpty(t, servers)
	headers := []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{
		FileKeyRef: &mcp.FileKeyRef{Path: corefixture.CapabilityPath(f, binding), Key: "AUTHORIZATION"},
	}}}
	require.Equal(t, runtime.MCPServer{
		Name: "superagent-" + binding.Role, Type: runtime.MCPTransportHTTP, URL: endpoint + "/apis/mcp/" + binding.Role, Headers: headers,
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
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, operator := corefixture.EventFixture(t, endpoint)
	corefixture.RemoteComputerFixtureFiles(t, f)
	file, err := os.ReadFile(f.Config)
	require.NoError(t, err)

	// Reserve the Router binding before enabling remote computer access.
	// The first process creates the Session using the new configuration.
	c, err := coreserver.LoadConfig(f.Config)
	require.NoError(t, err)
	store, err := coreserver.OpenStore(t.Context(), c, coreserver.TelemetryOptions{})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	config := string(file) + fmt.Sprintf(corefixture.RemoteComputerFixture, "http://127.0.0.1:1")
	corefixture.WriteFile(t, f.Config, config)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, 1, routerBinding.Generation)
	readRemoteComputerSession(t, massd, peer, routerBinding, f, p.Endpoint)
	router := startRoleMCP(t, f, routerBinding)
	issueBinding, _ := nativeWorkIssue(t, f, p, peer, router, "remote-computer")
	originalIssueSession := readRemoteComputerSession(t, massd, peer, issueBinding, f, p.Endpoint)
	issue := startRoleMCP(t, f, issueBinding)
	require.Len(t, queryTemplates(t, issue), 2)

	for _, template := range []string{"default", "review"} {
		request := corefixture.TicketInput(f.Dir, "make-remote-"+template)
		request.Template, request.Content = template, corefixture.WorkContent("Verify")
		work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", request)
		require.NotNil(t, work.SessionBinding)
		binding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
		readRemoteComputerSession(t, massd, peer, binding, f, p.Endpoint)
		call := peer.next(t, "turn/start")
		require.Equal(t, peer.nativeID(t, binding.SessionID), call.session)
		call.accept()
		corefixture.WaitWorkEvent(t, p, binding.StartEventID, "sent")
	}

	var direct rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&direct)(massd.CreateSessionV7(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "direct", Name: "remote-computer"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: f.Dir}},
	})))
	require.Nil(t, direct.Spec.Tools)
	require.Nil(t, direct.Spec.MCPServers)
	require.NotNil(t, direct.Status.EffectiveTools)
	require.False(t, direct.Status.EffectiveTools.RestrictLocal)
	configSent, ok := peer.nativeConfigs.Load(direct.Status.Agent.SessionID)
	require.True(t, ok)
	native := configSent.(nativeSubmitConfig)
	require.Nil(t, native.ShellTool)
	require.Nil(t, native.ViewImage)
	require.Nil(t, native.ImageGeneration)

	p.Stop(t, false)
	var closed rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&closed)(massd.CloseSessionV7(t.Context(), resource.SessionRef{Namespace: issueBinding.Namespace, Name: issueBinding.Name}, nil)))
	require.Equal(t, "offline", string(closed.Status.State))
	p = f.Start()
	restarted := corefixture.WaitBinding(t, p, "issue", issueBinding.OwnerID, "ready")
	require.Equal(t, issueBinding.SessionID, restarted.SessionID)
	require.Equal(t, issueBinding.Namespace+"/"+issueBinding.Name, restarted.Namespace+"/"+restarted.Name)
	resumedIssue := readRemoteComputerSession(t, massd, peer, restarted, f, p.Endpoint)
	require.Equal(t, originalIssueSession.Spec, resumedIssue.Spec)
	_, resumedByPeer := peer.resumeConfigs.Load(peer.nativeID(t, restarted.SessionID))
	require.True(t, resumedByPeer)
	p.Stop(t, false)

	originalIssueSession = seedLegacyRoleSession(t, f, massd, issueBinding, originalIssueSession, func(spec *resource.SessionSpec) {
		command := filepath.Join(f.Dir, "cua-mcp")
		require.NoError(t, os.WriteFile(command, []byte("#!/bin/sh\nexit 1\n"), 0o700))
		(*spec.MCPServers)[1] = runtime.MCPServer{
			Name: "cua-mcp", Type: runtime.MCPTransportStdio, Command: command,
			Args: []string{"--config", filepath.Join(f.Dir, "legacy-cua.yaml")},
		}
	})
	issueBinding.Name = originalIssueSession.Metadata.Name
	issueBinding.SessionID = originalIssueSession.Status.Agent.SessionID
	p = f.Start()
	blocked := corefixture.WaitBinding(t, p, "issue", issueBinding.OwnerID, "blocked")
	require.Equal(t, issueBinding.ID, blocked.ID)
	require.Equal(t, "remote_computer_configuration_changed", blocked.LastError)
	require.Equal(t, routerBinding.SessionID, corefixture.WaitBinding(t, p, "router", "", "ready").SessionID)

	message := corefixture.TriggerInput("held-for-remote-replacement")
	message.Message.ThreadID, message.ReplyTarget = corefixture.FixtureThreadID("held-for-remote-replacement"), nil
	source := corefixture.SubmitTriggerInput(t, p, f, message)
	notice := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, routerBinding.SessionID), notice.session)
	notice.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	route := corefixture.NewRoute("hold-for-remote-replacement", f.Dir, source)
	route.Targets[0].Create, route.Targets[0].IssueID = nil, issueBinding.OwnerID
	decision := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", route)
	heldEvent := decision.Targets[0].EventIDs[source.MessageID]
	require.NotEmpty(t, heldEvent)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, heldEvent, "pending").SentAt)
	peer.quiet(t, 200*time.Millisecond)

	operatorToken, err := os.ReadFile(operator)
	require.NoError(t, err)
	code, data := corefixture.Request(t, http.MethodPost, p.Endpoint, fmt.Sprintf("/apis/core/v1/session-bindings/%s/recoveries", blocked.ID),
		strings.TrimSpace(string(operatorToken)), map[string]any{
			"operationId": "retry-before-replace", "mode": "retry", "reconciliation": "Checked tool configuration",
			"acceptPossibleDuplicate": true,
		})
	require.Equal(t, http.StatusConflict, code, "%s", data)
	require.Contains(t, string(data), "role MCP or remote computer configuration changed")

	recovery := corefixture.RecoveryFor("replace-remote-issue", "replace", blocked.ID)
	recovery.StopRuntime = true
	replaced := corefixture.RecoverRoleBinding(t, p, operator, recovery)
	require.NotEmpty(t, replaced.ReplacementSessionBindingID)
	fresh := corefixture.WaitBinding(t, p, "issue", issueBinding.OwnerID, "ready")
	require.Equal(t, replaced.ReplacementSessionBindingID, fresh.ID)
	require.NotEqual(t, issueBinding.SessionID, fresh.SessionID)
	readRemoteComputerSession(t, massd, peer, fresh, f, p.Endpoint)
	resumed := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, fresh.SessionID), resumed.session)
	batch := decodeInternalBatch(t, resumed)
	require.True(t, slices.ContainsFunc(batch, func(event corefixture.InternalEvent) bool { return event.ID == heldEvent }))
	resumed.answer <- nativeSubmitAnswer{complete: true}
	require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, heldEvent, "sent").SentAt)
	recoveryEvents := corefixture.WorkEvents(t, p, "binding_recovered")
	require.Len(t, recoveryEvents, 1)
	recoveryID := recoveryEvents[0].ID
	if !slices.ContainsFunc(batch, func(event corefixture.InternalEvent) bool { return event.ID == recoveryID }) {
		next := peer.next(t, "turn/start")
		require.Equal(t, peer.nativeID(t, fresh.SessionID), next.session)
		decodeInternalBatch(t, next, recoveryID)
		next.answer <- nativeSubmitAnswer{complete: true}
	}
	corefixture.WaitWorkEvent(t, p, recoveryID, "sent")
	ref := resource.SessionRef{Namespace: issueBinding.Namespace, Name: issueBinding.Name}
	expected := originalIssueSession.Spec
	expected.Archived = true
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var previous rpcwire.SessionV7
		require.NoError(collect, rpcfixture.SaveResult(&previous)(massd.GetSessionV7(t.Context(), ref)))
		require.Equal(collect, issueBinding.Namespace+"/"+issueBinding.Name, previous.Metadata.Namespace+"/"+previous.Metadata.Name)
		require.Equal(collect, "offline", string(previous.Status.State))
		require.Equal(collect, expected, previous.Spec)
	}, 8*time.Second, 25*time.Millisecond)
}

// Seed the original spec and identity together. MASS creates a real Session
// with the older wire configuration while the test uses a controlled native peer.
func seedLegacyRoleSession(t *testing.T, f *corefixture.Fixture, massd *client.Client, binding sessionpkg.SessionBinding, original rpcwire.SessionV7, edit func(*resource.SessionSpec)) rpcwire.SessionV7 {
	t.Helper()
	spec := resource.SessionSpec{RuntimeRef: original.Spec.RuntimeRef.Name, SessionSpec: original.Spec.SessionSpec, Archived: original.Spec.Archived}
	oldPath := corefixture.CapabilityPath(f, binding)
	binding.Name += "-legacy"
	path := corefixture.CapabilityPath(f, binding)
	require.NoError(t, os.Rename(oldPath, path))
	for _, server := range *spec.MCPServers {
		server.Headers[0].ValueFrom.FileKeyRef.Path = path
	}
	edit(&spec)
	var legacy rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&legacy)(massd.CreateSessionV7(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: binding.Namespace, Name: binding.Name},
		Spec:     spec,
	})))
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	// Rebuild the synthetic row offline, as an installation originally created with this spec.
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var token string
	require.NoError(t, tx.QueryRowContext(t.Context(), "DELETE FROM session_bindings WHERE id=? RETURNING token", binding.ID).Scan(&token))
	binding.Name, binding.SessionID = legacy.Metadata.Name, legacy.Status.Agent.SessionID
	binding.SessionUID = legacy.Metadata.Namespace + "/" + legacy.Metadata.Name
	binding.CreationDigest, binding.IdentityDigest = sessionpkg.SpecDigest(spec, false), sessionpkg.SpecDigest(spec, true)
	raw, err := json.Marshal(binding)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,state,body)
 VALUES(?,?,?,?,?,?,?,?)`, binding.ID, binding.Role, binding.OwnerID, binding.Generation, binding.CreatedAt, token, binding.State, raw)
	require.NoError(t, err)
	err = tx.Commit()
	require.NoError(t, err)
	return legacy
}

func seedInterruptedRecovery(t *testing.T, f *corefixture.Fixture, binding sessionpkg.SessionBinding, recovery sessionpkg.RecoveryRequest) {
	t.Helper()
	pending, err := json.Marshal(sessionpkg.Recovery{
		RecoveryRequest: recovery, ID: recovery.OperationID, Status: "reconciling",
		SessionID: binding.SessionID, SessionUID: binding.Namespace + "/" + binding.Name, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	key := sha256.Sum256([]byte(binding.ID + "\x00" + recovery.OperationID))
	_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET state='recovering',
		recovery_operations=json_insert(recovery_operations,?1,json(?2)),
		body=json_set(body,'$.state','recovering','$.recovery',json(?2)) WHERE id=?3`,
		"$.recovery_"+hex.EncodeToString(key[:16]), string(pending), binding.ID)
	require.NoError(t, err)
	require.NoError(t, db.Close())
}

func settleRouterReplacementBatch(t *testing.T, p *corefixture.Process, peer *nativeSubmitPeer, sessionID, routeID string) {
	t.Helper()
	recovered := corefixture.WorkEvents(t, p, "binding_recovered")
	require.Len(t, recovered, 1)
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, sessionID), call.session)
	decodeInternalBatch(t, call, routeID, recovered[0].ID)
	for _, id := range []string{routeID, recovered[0].ID} {
		require.Empty(t, corefixture.WaitWorkEvent(t, p, id, "dispatching").SentAt)
	}
	call.answer <- nativeSubmitAnswer{complete: true}
	for _, id := range []string{routeID, recovered[0].ID} {
		require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, id, "sent").SentAt)
	}
	corefixture.WaitRouteStatus(t, p, routeID, "sent")
}

func TestInterruptedRetryAfterMCPChange(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, operator := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	p.Stop(t, false)
	retry := corefixture.RecoveryFor("retry-router", "retry", router.ID)
	seedInterruptedRecovery(t, f, router, retry)
	config, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, string(config)+"externalURL: https://core.example.com\n")
	p = f.Start()
	token, err := os.ReadFile(operator)
	require.NoError(t, err)
	reject := func(id, mode, message string) {
		t.Helper()
		status, data := corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/session-bindings/"+router.ID+"/recoveries",
			strings.TrimSpace(string(token)), map[string]any{
				"operationId": id, "mode": mode, "reconciliation": retry.Reconciliation, "acceptPossibleDuplicate": true,
			})
		require.Equal(t, http.StatusConflict, status, "%s", data)
		require.Contains(t, string(data), message)
	}
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("pending-during-retry"))
	reject("premature", "replace", "original operationId")
	reject(retry.OperationID, "replace", "different recovery input")
	reject(retry.OperationID, "retry", "configuration changed")
	p.Stop(t, true)
	p = f.Start()
	current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+router.ID)
	require.NotNil(t, current.Recovery)
	require.Equal(t, retry, current.Recovery.RecoveryRequest)
	require.Equal(t, "blocked", current.Recovery.Status)
	require.Contains(t, current.Recovery.LastError, "configuration changed")
	reject("new-retry", "retry", "configuration changed")
	corefixture.WaitRouteStatus(t, p, source.EventID, "pending")
	peer.quiet(t, 100*time.Millisecond)

	replace := corefixture.RecoveryFor("replace-router", "replace", router.ID)
	replace.StopRuntime = true
	receipt := corefixture.RecoverRoleBinding(t, p, operator, replace)
	fresh := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, receipt.ReplacementSessionBindingID, fresh.ID)
	require.Equal(t, router.Generation+1, fresh.Generation)
	settleRouterReplacementBatch(t, p, peer, fresh.SessionID, source.EventID)
	require.Equal(t, receipt, corefixture.RecoverRoleBinding(t, p, operator, replace))
	require.Len(t, corefixture.WorkEvents(t, p, "binding_recovered"), 1)
	peer.quiet(t, 1200*time.Millisecond)
}

func TestChangedMCPRouterReplacement(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, operator := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	var original rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&original)(massd.GetSessionV7(t.Context(), resource.SessionRef{Namespace: router.Namespace, Name: router.Name})))
	p.Stop(t, false)

	legacy := seedLegacyRoleSession(t, f, massd, router, original, func(spec *resource.SessionSpec) {
		*spec.MCPServers = append(*spec.MCPServers, runtime.MCPServer{
			Name: "other-service", Type: runtime.MCPTransportHTTP, URL: "https://other.example.com/mcp",
		})
	})
	p = f.Start()
	blocked := corefixture.WaitBinding(t, p, "router", "", "blocked")
	require.Equal(t, router.ID, blocked.ID)
	require.Equal(t, legacy.Status.Agent.SessionID, blocked.SessionID)
	require.Equal(t, "remote_computer_configuration_changed", blocked.LastError)

	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("router-awaiting-mcp-replacement"))
	require.Empty(t, corefixture.WaitWorkEvent(t, p, source.EventID, "pending").SentAt)
	peer.quiet(t, 100*time.Millisecond)
	recovery := corefixture.RecoveryFor("replace-router", "replace", blocked.ID)
	recovery.StopRuntime = true

	// Simulate a restart after persisting the operation and before releasing the owner.
	p.Stop(t, false)
	seedInterruptedRecovery(t, f, blocked, recovery)
	p = f.Start()
	replaced := corefixture.RecoverRoleBinding(t, p, operator, recovery)
	fresh := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, replaced.ReplacementSessionBindingID, fresh.ID)
	require.Equal(t, blocked.Generation+1, fresh.Generation)
	require.NotEqual(t, legacy.Metadata.Namespace+"/"+legacy.Metadata.Name, fresh.Namespace+"/"+fresh.Name)
	var current rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&current)(massd.GetSessionV7(t.Context(), resource.SessionRef{Namespace: fresh.Namespace, Name: fresh.Name})))
	require.Len(t, *current.Spec.MCPServers, 1)
	require.Equal(t, "superagent-router", (*current.Spec.MCPServers)[0].Name)
	require.Equal(t, p.Endpoint+"/apis/mcp/router", (*current.Spec.MCPServers)[0].URL)
	settleRouterReplacementBatch(t, p, peer, fresh.SessionID, source.EventID)
	require.Equal(t, replaced, corefixture.RecoverRoleBinding(t, p, operator, recovery))
	require.Len(t, corefixture.WorkEvents(t, p, "binding_recovered"), 1)
	peer.quiet(t, 1200*time.Millisecond)
	var old rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&old)(massd.GetSessionV7(t.Context(), resource.SessionRef{NativeID: legacy.Status.Agent.SessionID})))
	require.Equal(t, "offline", string(old.Status.State))
	require.Equal(t, legacy.Spec, old.Spec)
}

func TestRemoteComputerHTTPDirectory(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	corefixture.RemoteComputerFixtureFiles(t, f)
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
		if len(auth) != 1 || auth[0] != "Bearer "+corefixture.RelayAdminFixture {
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
			_, _ = w.Write([]byte(`[{"id":"machine-02","name":"name ` + corefixture.RelayAccessFixture + `"}]`))
		case 3:
			http.Error(w, corefixture.RelayAdminFixture, http.StatusUnauthorized)
		case 4:
			http.Error(w, corefixture.RelayAccessFixture, http.StatusServiceUnavailable)
		case 5:
			http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
		default:
			_, _ = w.Write([]byte(`null`))
		}
	}))
	defer relay.Close()
	corefixture.WriteTestCA(t, f, relay.Certificate())
	file, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, string(file)+fmt.Sprintf(corefixture.RemoteComputerFixture, relay.URL)+"    caFile: ./relay-ca.pem\n")
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	issue, _ := nativeWorkIssue(t, f, p, peer, startRoleMCP(t, f, router), "cua-directory")
	cuaToken := corefixture.RoleToken(t, f, issue)
	doCUA := func(method string, params any) (int, []byte) {
		t.Helper()
		req, err := corefixture.NewMCPRequestAt(t.Context(), p.Endpoint+"/apis/mcp/cua", cuaToken, method, 1, params)
		require.NoError(t, err)
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Empty(t, response.Header.Get("Mcp-Session-Id"))
		return response.StatusCode, body
	}
	requestCUA := func(method string, params any) []byte {
		t.Helper()
		status, body := doCUA(method, params)
		require.Equal(t, http.StatusOK, status, "%s", body)
		return body
	}
	discover := requestCUA("server/discover", nil)
	require.Contains(t, string(discover), `"name":"cua-mcp"`)
	tools := requestCUA("tools/list", nil)
	require.Contains(t, string(tools), "list_computers")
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
		body := requestCUA("tools/call", map[string]any{"name": "list_computers", "arguments": map[string]any{}})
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
		for _, private := range []string{corefixture.RelayAdminFixture, corefixture.RelayAccessFixture, "private-relay", relay.URL} {
			require.NotContains(t, string(body), private)
		}
	}
	rejected := requestCUA("tools/call", map[string]any{"name": "list_computers", "arguments": map[string]any{"relayURL": "https://ignored.test"}})
	require.Contains(t, string(rejected), "unexpected additional properties")

	var archived rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&archived)(massd.ArchiveSessionV7(t.Context(), resource.SessionRef{Namespace: issue.Namespace, Name: issue.Name}, false)))
	require.True(t, archived.Spec.Archived)
	status, body := doCUA("tools/call", map[string]any{"name": "list_computers", "arguments": map[string]any{}})
	errorCode(t, status, body, http.StatusConflict, "stale_binding")
	p.Stop(t, false)
}

type claudeCUACall struct {
	Method    string
	NativePID int
	Binding   struct {
		ID       string
		Role     string
		IssueID  string `json:"issueId"`
		TicketID string `json:"ticketId"`
	}
	Resumed           bool
	Server            string
	MCPURL            string `json:"mcpUrl"`
	MCPPath           string `json:"mcpPath"`
	ProtocolVersion   string
	SupportedVersions []string `json:"supportedVersions"`
	Tool              string
	CredentialSHA256  string          `json:"credentialSha256"`
	StructuredContent json.RawMessage `json:"structuredContent"`
}

func readClaudeCUACalls(t *testing.T, dir string) []claudeCUACall {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "mcp.jsonl"))
	if err != nil {
		return nil
	}
	var calls []claudeCUACall
	for line := range strings.SplitSeq(string(raw), "\n") {
		var call claudeCUACall
		if json.Unmarshal([]byte(line), &call) == nil && call.Method == "cua_mcp" {
			calls = append(calls, call)
		}
	}
	return calls
}

// The controlled Claude peer reads the MCP configuration sent to initialize,
// then calls the injected CUA URL with the injected Authorization value on
// both a fresh Session and its resumed generation.
func TestClaudeRemoteComputerInjectsCUAMCPForOpenAndResume(t *testing.T) {
	t.Parallel()
	endpoint, c, native, _, workspace, _ := startClaudeBindingPeer(t)
	f, _ := corefixture.EventFixture(t, endpoint)
	raw, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	fixtureWorkspace, err := filepath.EvalSymlinks(f.Dir)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, strings.Replace(
		string(raw), fmt.Sprintf("workspace: %q", fixtureWorkspace), fmt.Sprintf("workspace: %q", workspace), 1,
	))
	corefixture.RemoteComputerFixtureFiles(t, f)

	var directoryRequests atomic.Int32
	relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/proxy/cua/relay/v1/machines" {
			t.Errorf("unexpected Relay request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if auth := r.Header.Values("Authorization"); len(auth) != 1 || auth[0] != "Bearer "+corefixture.RelayAdminFixture {
			t.Error("Relay directory request did not carry the administrator credential")
			http.Error(w, "bad authorization", http.StatusUnauthorized)
			return
		}
		directoryRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"machine-01","name":"Online One"}]`))
	}))
	defer relay.Close()
	corefixture.WriteTestCA(t, f, relay.Certificate())
	current, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config,
		string(current)+fmt.Sprintf(corefixture.RemoteComputerFixture, relay.URL)+"    caFile: ./relay-ca.pem\n")

	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("claude-cua"))
	defer logClaudeFixtureRouteFailure(t, f.Data, native, source.EventID)
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	decision := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages",
		corefixture.NewRoute("claude-cua", workspace, source))
	issueBinding := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	issue := startRoleMCP(t, f, issueBinding)
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", decision.Targets[0].IssueID)
	create := corefixture.TicketInput(workspace, "claude-cua-ticket")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	opened := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")

	const wantComputers = `{"computers":[{"computer_id":"machine-01","name":"Online One","online":true}]}`
	fingerprint := func(binding sessionpkg.SessionBinding) string {
		sum := sha256.Sum256([]byte("Bearer " + corefixture.RoleToken(t, f, binding)))
		return hex.EncodeToString(sum[:])
	}
	find := func(resumed bool) (claudeCUACall, bool) {
		for _, call := range readClaudeCUACalls(t, native) {
			if call.Binding.TicketID == work.Ticket.ID && call.Tool == "list_computers" && call.Resumed == resumed {
				return call, true
			}
		}
		return claudeCUACall{}, false
	}
	assertCall := func(call claudeCUACall, resumed bool, credential string) {
		require.Equal(t, resumed, call.Resumed)
		require.Equal(t, "cua-mcp", call.Server)
		require.Equal(t, p.Endpoint+"/apis/mcp/cua", call.MCPURL)
		require.Equal(t, "/apis/mcp/cua", call.MCPPath)
		require.Equal(t, corefixture.MCPTestProtocolVersion, call.ProtocolVersion)
		require.Equal(t, []string{corefixture.MCPTestProtocolVersion}, call.SupportedVersions)
		require.Equal(t, "list_computers", call.Tool)
		require.Equal(t, credential, call.CredentialSHA256)
		require.JSONEq(t, wantComputers, string(call.StructuredContent))
	}

	var openCall claudeCUACall
	openCredential := fingerprint(opened)
	var found bool
	require.Eventually(t, func() bool {
		openCall, found = find(false)
		return found
	}, 10*time.Second, 25*time.Millisecond, "fresh Ticket Session must call CUA through the injected MCP config")
	assertCall(openCall, false, openCredential)

	var released rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&released)(c.CloseSessionV7(t.Context(), resource.SessionRef{Namespace: opened.Namespace, Name: opened.Name}, nil)))
	ticket := mcpWork[ticketpkg.Ticket](t, issue, "get_ticket", map[string]string{"ticketId": work.Ticket.ID})
	update := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", ticketpkg.TicketRequest{
		OperationID: "claude-cua-resume", TicketID: ticket.ID, ExpectedRevision: ticket.Revision,
		Content: corefixture.WorkContent("Continue after closing the Session."),
	})
	corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
	resumed := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	require.Equal(t, opened.SessionID, resumed.SessionID)
	require.Equal(t, opened.Namespace+"/"+opened.Name, resumed.Namespace+"/"+resumed.Name)

	var resumeCall claudeCUACall
	resumeCredential := fingerprint(resumed)
	found = false
	require.Eventually(t, func() bool {
		resumeCall, found = find(true)
		return found
	}, 10*time.Second, 25*time.Millisecond, "resumed Ticket Session must call CUA through the injected MCP config")
	assertCall(resumeCall, true, resumeCredential)
	require.Equal(t, openCall.Binding.ID, resumeCall.Binding.ID)
	require.Positive(t, directoryRequests.Load(), "Core must read the temporary Relay directory")
	p.Stop(t, false)
}
