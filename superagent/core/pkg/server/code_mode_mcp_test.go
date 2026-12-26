package server

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/transport"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type codeModeTestSessionAPI struct {
	transport.API
	archived map[string]bool
}

func (a *codeModeTestSessionAPI) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if ref.SessionID == "" {
		return resource.Session{}, transport.Invalid()
	}
	return resource.Session{
		Metadata: resource.Metadata{UID: ref.SessionID + "-uid"},
		Status:   resource.SessionStatus{SessionID: ref.SessionID},
		Spec:     resource.SessionSpec{Archived: a.archived[ref.SessionID]},
	}, nil
}

func startCodeModeTestSessionEndpoint(t *testing.T, api *codeModeTestSessionAPI) string {
	t.Helper()
	rpc, err := transport.New(api, transport.Options{WriteTimeout: time.Second, ServerVersion: "code-mode-test"})
	require.NoError(t, err)
	srv := httptest.NewServer(rpc)
	t.Cleanup(func() {
		rpc.Shutdown()
		srv.Close()
	})
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/jsonrpc"
}

func TestCodeModeMCPEndpoint(t *testing.T) {
	ctx := t.Context()
	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = false // Must stay mounted regardless of flag.
	require.NoError(t, os.MkdirAll(cfg.DataDir, 0o700))
	creds, err := cfg.loadCredentials(true)
	require.NoError(t, err)

	store, err := OpenStore(ctx, cfg, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	// Attach an in-memory metric reader to assert recordMCPTool attributes.
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = meterProvider.Shutdown(ctx) })
	store.telemetry.mcpToolDuration, err = meterProvider.Meter("test").Float64Histogram("superagent.mcp.tool.duration")
	require.NoError(t, err)

	sessionAPI := &codeModeTestSessionAPI{archived: map[string]bool{}}
	cfg.Massd = &MassdConfig{Endpoint: startCodeModeTestSessionEndpoint(t, sessionAPI)}
	srv := &Server{store: store, config: cfg, credentials: creds}
	api := srv.newHTTPAPI()
	httpSrv := httptest.NewServer(api.router)
	t.Cleanup(httpSrv.Close)

	// Prepare ready router, issue, and ticket bindings with distinct native session IDs.
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	router, err := readBinding(ctx, storage.EntClientForTx(tx).SessionBinding)
	require.NoError(t, err)
	issueID, err := store.issue.Create(ctx, tx, "issue", issuepkg.CreateRequest{Title: "Code Mode Issue", Workspace: t.TempDir()}, model.Now())
	require.NoError(t, err)
	issue, err := issuepkg.Read(ctx, tx, issueID)
	require.NoError(t, err)
	issueBinding, err := readBindingByID(ctx, tx, issue.SessionBindingID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	markReady := func(b *sessionpkg.SessionBinding, sessionID string) {
		t.Helper()
		b.State, b.SessionID, b.SessionUID = "ready", sessionID, sessionID+"-uid"
		b.Name, b.Namespace = "", ""
		tx, err := store.database().BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		require.NoError(t, saveBinding(ctx, tx, *b))
		require.NoError(t, tx.Commit())
	}
	markReady(&router, "router-session")
	markReady(&issueBinding, "issue-session")

	rawTicketReq, err := json.Marshal(ticketpkg.CreateTicketRequest{
		OperationID: "cm-ticket-1",
		Title:       "Code Mode Ticket",
		Content:     ticketpkg.Markdown("Work"),
		Template:    store.config.Sessions.Ticket.Templates[0].Name,
	})
	require.NoError(t, err)
	ticketResp, err := store.ticket.Command(ctx, ticketBindingFromCore(issueBinding), "create_ticket", rawTicketReq)
	require.NoError(t, err)
	var receipt ticketpkg.WorkReceipt
	require.NoError(t, json.Unmarshal(ticketResp, &receipt))
	require.NotNil(t, receipt.SessionBinding)
	ticketBinding := coreBindingFromTicket(*receipt.SessionBinding)
	markReady(&ticketBinding, "ticket-session")

	var routerRoleToken string
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT token FROM session_bindings WHERE id=?", router.ID).Scan(&routerRoleToken))

	type rpcResponse struct {
		Status int
		Header http.Header
		Result struct {
			Meta              map[string]json.RawMessage `json:"_meta"`
			CacheScope        string                     `json:"cacheScope"`
			TTLMs             *int                       `json:"ttlMs"`
			Tools             []mcp.Tool                 `json:"tools"`
			IsError           bool                       `json:"isError"`
			StructuredContent json.RawMessage            `json:"structuredContent"`
		}
		Error *struct {
			Code    int
			Message string
			Data    *model.Error
		}
		Raw []byte
	}

	post := func(t *testing.T, authHeader, method, toolName string, params map[string]any, extraHeaders map[string]string) rpcResponse {
		t.Helper()
		meta := map[string]any{
			mcp.MetaKeyProtocolVersion:    mcppkg.ModernProtocolVersion,
			mcp.MetaKeyClientCapabilities: map[string]any{},
		}
		if existing, ok := params["_meta"].(map[string]any); ok {
			maps.Copy(meta, existing)
		}
		bodyParams := make(map[string]any, len(params)+1)
		maps.Copy(bodyParams, params)
		bodyParams["_meta"] = meta
		payload, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  method,
			"params":  bodyParams,
		})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpSrv.URL+mcppkg.CodeModePath, bytes.NewReader(payload))
		require.NoError(t, err)
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(mcppkg.ProtocolVersionHeader, mcppkg.ModernProtocolVersion)
		req.Header.Set(mcppkg.MethodHeader, method)
		if toolName != "" {
			req.Header.Set(mcppkg.NameHeader, toolName)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		out := rpcResponse{Status: resp.StatusCode, Header: resp.Header, Raw: raw}
		_ = json.Unmarshal(raw, &out)
		return out
	}

	bridgeAuth := "Bearer " + creds.mcpBridgeToken
	callTool := func(t *testing.T, toolName string, args, meta map[string]any) rpcResponse {
		t.Helper()
		params := map[string]any{"name": toolName}
		if args != nil {
			params["arguments"] = args
		}
		if meta != nil {
			params["_meta"] = meta
		}
		return post(t, bridgeAuth, "tools/call", toolName, params, nil)
	}

	t.Run("strict mcp-bridge token auth", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			auth string
		}{
			{"missing", ""},
			{"malformed", "Token " + creds.mcpBridgeToken},
			{"admin token", "Bearer " + creds.adminToken},
			{"triggers token", "Bearer " + creds.triggerToken},
			{"role capability token", "Bearer " + routerRoleToken},
			{"unknown token", "Bearer wrong-token-value"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp := post(t, tc.auth, "tools/list", "", nil, nil)
				require.Equal(t, http.StatusUnauthorized, resp.Status, string(resp.Raw))
				require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
			})
		}
		// Multiple Authorization headers must also be rejected.
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpSrv.URL+mcppkg.CodeModePath, strings.NewReader(`{}`))
		require.NoError(t, err)
		req.Header.Add("Authorization", bridgeAuth)
		req.Header.Add("Authorization", bridgeAuth)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("discover and tools/list work without binding while feature flag is false", func(t *testing.T) {
		disc := post(t, bridgeAuth, "server/discover", "", nil, nil)
		require.Equal(t, http.StatusOK, disc.Status, string(disc.Raw))
		require.Equal(t, "private", disc.Result.CacheScope)
		require.NotNil(t, disc.Result.TTLMs)
		require.Equal(t, 0, *disc.Result.TTLMs)
		require.Contains(t, string(disc.Result.Meta[mcp.MetaKeyServerInfo]), mcppkg.BridgeServerName)

		listed := post(t, bridgeAuth, "tools/list", "", nil, nil)
		require.Equal(t, http.StatusOK, listed.Status, string(listed.Raw))
		require.Equal(t, "private", listed.Result.CacheScope)
		require.Len(t, listed.Result.Tools, 3)
		require.Equal(t, mcppkg.CodeModeToolSearch, listed.Result.Tools[0].Name)
		require.Equal(t, mcppkg.CodeModeToolDescribe, listed.Result.Tools[1].Name)
		require.Equal(t, mcppkg.CodeModeToolExecute, listed.Result.Tools[2].Name)
	})

	t.Run("identity resolution across client meta keys and conflicts", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			key  string
		}{
			{"codex", mcppkg.CodexThreadMetaKey},
			{"antigravity", mcppkg.AntigravityConversationMetaKey},
			{"opencode", mcppkg.OpenCodeSessionMetaKey},
			{"claude", mcppkg.ClaudeSessionMetaKey},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp := callTool(t, mcppkg.CodeModeToolSearch, map[string]any{}, map[string]any{tc.key: "issue-session"})
				require.Equal(t, http.StatusOK, resp.Status, string(resp.Raw))
				require.False(t, resp.Result.IsError, string(resp.Raw))
				var body struct {
					Bound bool   `json:"bound"`
					Role  string `json:"role"`
				}
				require.NoError(t, json.Unmarshal(resp.Result.StructuredContent, &body))
				require.True(t, body.Bound)
				require.Equal(t, "issue", body.Role)
			})
		}

		// Matching duplicate keys succeed.
		agree := callTool(t, mcppkg.CodeModeToolSearch, map[string]any{}, map[string]any{
			mcppkg.CodexThreadMetaKey:   "issue-session",
			mcppkg.ClaudeSessionMetaKey: "issue-session",
		})
		require.False(t, agree.Result.IsError, string(agree.Raw))

		// Conflicting distinct IDs are rejected on all tools.
		for _, toolName := range []string{mcppkg.CodeModeToolSearch, mcppkg.CodeModeToolDescribe, mcppkg.CodeModeToolExecute} {
			args := map[string]any{}
			switch toolName {
			case mcppkg.CodeModeToolDescribe:
				args = map[string]any{"tools": []string{"get_issue"}}
			case mcppkg.CodeModeToolExecute:
				args = map[string]any{"tool": "get_issue"}
			}
			conflict := callTool(t, toolName, args, map[string]any{
				mcppkg.CodexThreadMetaKey:   "issue-session",
				mcppkg.ClaudeSessionMetaKey: "router-session",
			})
			require.Equal(t, http.StatusOK, conflict.Status, string(conflict.Raw))
			require.True(t, conflict.Result.IsError, string(conflict.Raw))
			require.Contains(t, string(conflict.Result.StructuredContent), "invalid_argument")
		}

		// Non-string and NUL metadata are rejected.
		nonString := callTool(t, mcppkg.CodeModeToolSearch, map[string]any{}, map[string]any{mcppkg.CodexThreadMetaKey: 123})
		require.True(t, nonString.Result.IsError)
		require.Contains(t, string(nonString.Result.StructuredContent), "invalid_argument")

		withNUL := callTool(t, mcppkg.CodeModeToolSearch, map[string]any{}, map[string]any{mcppkg.CodexThreadMetaKey: "issue\x00session"})
		require.True(t, withNUL.Result.IsError)
		require.Contains(t, string(withNUL.Result.StructuredContent), "invalid_argument")
	})

	t.Run("missing identity and unbound sessions leak no schemas", func(t *testing.T) {
		// Spoofed threadId inside arguments is ignored.
		missingSearch := callTool(t, mcppkg.CodeModeToolSearch, map[string]any{}, nil)
		require.Equal(t, http.StatusOK, missingSearch.Status)
		require.False(t, missingSearch.Result.IsError)
		require.Contains(t, string(missingSearch.Result.StructuredContent), `"bound":false`)

		missingExec := callTool(t, mcppkg.CodeModeToolExecute, map[string]any{
			"tool":      "get_issue",
			"arguments": map[string]any{"threadId": "issue-session"},
		}, nil)
		require.Equal(t, http.StatusOK, missingExec.Status)
		require.True(t, missingExec.Result.IsError)
		require.Contains(t, string(missingExec.Result.StructuredContent), "failed_precondition")

		missingDesc := callTool(t, mcppkg.CodeModeToolDescribe, map[string]any{"tools": []string{"get_issue"}}, nil)
		require.Equal(t, http.StatusOK, missingDesc.Status)
		require.True(t, missingDesc.Result.IsError)
		require.NotContains(t, string(missingDesc.Result.StructuredContent), "inputSchema")

		unboundMeta := map[string]any{mcppkg.CodexThreadMetaKey: "normal-unbound-session"}
		unboundSearch := callTool(t, mcppkg.CodeModeToolSearch, map[string]any{}, unboundMeta)
		require.Equal(t, http.StatusOK, unboundSearch.Status)
		require.False(t, unboundSearch.Result.IsError)
		var out struct {
			Bound   bool   `json:"bound"`
			Tools   []any  `json:"tools"`
			Message string `json:"message"`
		}
		require.NoError(t, json.Unmarshal(unboundSearch.Result.StructuredContent, &out))
		require.False(t, out.Bound)
		require.Empty(t, out.Tools)
		require.NotEmpty(t, out.Message)

		unboundDesc := callTool(t, mcppkg.CodeModeToolDescribe, map[string]any{"tools": []string{"get_issue"}}, unboundMeta)
		require.Equal(t, http.StatusOK, unboundDesc.Status)
		require.True(t, unboundDesc.Result.IsError)
		require.Contains(t, string(unboundDesc.Result.StructuredContent), "failed_precondition")
		require.NotContains(t, string(unboundDesc.Result.StructuredContent), "inputSchema")

		unboundExec := callTool(t, mcppkg.CodeModeToolExecute, map[string]any{"tool": "get_issue"}, unboundMeta)
		require.Equal(t, http.StatusOK, unboundExec.Status)
		require.True(t, unboundExec.Result.IsError)
		require.Contains(t, string(unboundExec.Result.StructuredContent), "failed_precondition")
	})

	t.Run("search_tools and describe enforce role scoping", func(t *testing.T) {
		issueMeta := map[string]any{mcppkg.CodexThreadMetaKey: "issue-session"}
		all := callTool(t, mcppkg.CodeModeToolSearch, map[string]any{}, issueMeta)
		require.False(t, all.Result.IsError, string(all.Raw))
		require.NotContains(t, string(all.Result.StructuredContent), "inputSchema")
		var allBody struct {
			Bound bool                         `json:"bound"`
			Role  string                       `json:"role"`
			Tools []mcppkg.CodeModeToolSummary `json:"tools"`
		}
		require.NoError(t, json.Unmarshal(all.Result.StructuredContent, &allBody))
		require.True(t, allBody.Bound)
		require.Equal(t, "issue", allBody.Role)
		require.Len(t, allBody.Tools, len(mcppkg.RoleTools("issue")))

		cron := callTool(t, mcppkg.CodeModeToolSearch, map[string]any{"keyword": "cron"}, issueMeta)
		require.False(t, cron.Result.IsError, string(cron.Raw))
		require.Contains(t, string(cron.Result.StructuredContent), "create_scheduled_task")

		desc := callTool(t, mcppkg.CodeModeToolDescribe, map[string]any{"tools": []string{"get_issue", "register_pull_requests"}}, issueMeta)
		require.False(t, desc.Result.IsError, string(desc.Raw))
		var descBody struct {
			Tools []mcppkg.CodeModeToolDescription `json:"tools"`
		}
		require.NoError(t, json.Unmarshal(desc.Result.StructuredContent, &descBody))
		require.Len(t, descBody.Tools, 2)
		require.Equal(t, "get_issue", descBody.Tools[0].Name)
		require.NotNil(t, descBody.Tools[0].InputSchema)

		// Duplicates rejected with zero schema leaked.
		dup := callTool(t, mcppkg.CodeModeToolDescribe, map[string]any{"tools": []string{"get_issue", "get_issue"}}, issueMeta)
		require.True(t, dup.Result.IsError)
		require.Contains(t, string(dup.Result.StructuredContent), "invalid_argument")
		require.NotContains(t, string(dup.Result.StructuredContent), "inputSchema")

		// Cross-role tool in batch rejects entire call with forbidden and zero schema leaked.
		cross := callTool(t, mcppkg.CodeModeToolDescribe, map[string]any{"tools": []string{"get_issue", "route_trigger_messages"}}, issueMeta)
		require.True(t, cross.Result.IsError)
		require.Contains(t, string(cross.Result.StructuredContent), "forbidden")
		require.NotContains(t, string(cross.Result.StructuredContent), "inputSchema")

		// Unknown tool rejects with forbidden (same uniform error, no schema leaked).
		unknown := callTool(t, mcppkg.CodeModeToolDescribe, map[string]any{"tools": []string{"nonexistent_tool"}}, issueMeta)
		require.True(t, unknown.Result.IsError)
		require.Contains(t, string(unknown.Result.StructuredContent), "forbidden")
		require.NotContains(t, string(unknown.Result.StructuredContent), "inputSchema")
	})

	t.Run("execute calls real role tools and records underlying tool metric name", func(t *testing.T) {
		execIssue := callTool(t, mcppkg.CodeModeToolExecute, map[string]any{"tool": "get_issue"}, map[string]any{mcppkg.CodexThreadMetaKey: "issue-session"})
		require.Equal(t, http.StatusOK, execIssue.Status, string(execIssue.Raw))
		require.False(t, execIssue.Result.IsError, string(execIssue.Raw))
		require.Contains(t, string(execIssue.Result.StructuredContent), issueID)

		execTicket := callTool(t, mcppkg.CodeModeToolExecute, map[string]any{"tool": "get_ticket", "arguments": map[string]any{}}, map[string]any{mcppkg.ClaudeSessionMetaKey: "ticket-session"})
		require.Equal(t, http.StatusOK, execTicket.Status, string(execTicket.Raw))
		require.False(t, execTicket.Result.IsError, string(execTicket.Raw))
		require.Contains(t, string(execTicket.Result.StructuredContent), ticketBinding.OwnerID)

		execForbidden := callTool(t, mcppkg.CodeModeToolExecute, map[string]any{"tool": "route_trigger_messages"}, map[string]any{mcppkg.ClaudeSessionMetaKey: "ticket-session"})
		require.True(t, execForbidden.Result.IsError)
		require.Contains(t, string(execForbidden.Result.StructuredContent), "forbidden")

		execUnknown := callTool(t, mcppkg.CodeModeToolExecute, map[string]any{"tool": "bogus_tool"}, map[string]any{mcppkg.ClaudeSessionMetaKey: "ticket-session"})
		require.True(t, execUnknown.Result.IsError)
		require.Contains(t, string(execUnknown.Result.StructuredContent), "forbidden")

		// Invalid execute arguments.
		execNullArgs := callTool(t, mcppkg.CodeModeToolExecute, map[string]any{"tool": "get_issue", "arguments": nil}, map[string]any{mcppkg.CodexThreadMetaKey: "issue-session"})
		require.True(t, execNullArgs.Result.IsError)
		require.Contains(t, string(execNullArgs.Result.StructuredContent), "invalid_argument")

		// Collect recorded histogram attributes.
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(ctx, &rm))
		recorded := map[string]string{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != "superagent.mcp.tool.duration" {
					continue
				}
				hist, ok := m.Data.(metricdata.Histogram[float64])
				require.True(t, ok)
				for _, dp := range hist.DataPoints {
					tool, _ := dp.Attributes.Value(attribute.Key("superagent.tool"))
					outcome, _ := dp.Attributes.Value(attribute.Key("superagent.outcome"))
					recorded[tool.AsString()] = outcome.AsString()
				}
			}
		}
		require.Equal(t, "ok", recorded["get_issue"])
		require.Equal(t, "ok", recorded["get_ticket"])
		require.Equal(t, "forbidden", recorded["route_trigger_messages"])
		require.Equal(t, "forbidden", recorded["_unknown"])
		require.NotContains(t, recorded, "execute")
	})

	t.Run("archived session rejected via checkRoleSession", func(t *testing.T) {
		sessionAPI.archived["issue-session"] = true
		defer delete(sessionAPI.archived, "issue-session")
		meta := map[string]any{mcppkg.CodexThreadMetaKey: "issue-session"}

		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{mcppkg.CodeModeToolSearch, map[string]any{}},
			{mcppkg.CodeModeToolDescribe, map[string]any{"tools": []string{"get_issue"}}},
			{mcppkg.CodeModeToolExecute, map[string]any{"tool": "get_issue"}},
		} {
			resp := callTool(t, tc.tool, tc.args, meta)
			require.Equal(t, http.StatusOK, resp.Status, string(resp.Raw))
			require.True(t, resp.Result.IsError, string(resp.Raw))
			require.Contains(t, string(resp.Result.StructuredContent), "stale_binding")
		}
	})

	t.Run("non-ready binding rejected", func(t *testing.T) {
		pendingID := "pending-issue-binding"
		ownerID := addBindingOwner(ctx, t, store.database(), issueID, "pending-ticket-owner")
		pending := sessionpkg.SessionBinding{
			ID: pendingID, Role: "ticket", OwnerID: ownerID, Generation: 1,
			IssueID: issueID, TicketID: ownerID,
			SessionID: "pending-session", SessionUID: "pending-session-uid",
			State: "pending", CreatedAt: model.Now(),
		}
		body, err := json.Marshal(pending)
		require.NoError(t, err)
		require.NoError(t, store.entClient().SessionBinding.Create().
			SetBusinessID(pending.ID).SetRole(pending.Role).SetOwnerID(pending.OwnerID).
			SetGeneration(pending.Generation).SetCreatedAt(pending.CreatedAt).
			SetToken("cap_pending-token-value").SetBody(body).
			SetState(pending.State).Exec(ctx))

		resp := callTool(t, mcppkg.CodeModeToolSearch, map[string]any{}, map[string]any{mcppkg.CodexThreadMetaKey: "pending-session"})
		require.Equal(t, http.StatusOK, resp.Status)
		require.True(t, resp.Result.IsError)
		require.Contains(t, string(resp.Result.StructuredContent), "stale_binding")
	})

	t.Run("multiple active bindings matching session_id rejected as conflict", func(t *testing.T) {
		ownerID := addBindingOwner(ctx, t, store.database(), issueID, "dup-ticket-owner")
		dup := sessionpkg.SessionBinding{
			ID: "dup-session-binding", Role: "ticket", OwnerID: ownerID, Generation: 1,
			IssueID: issueID, TicketID: ownerID,
			SessionID: "issue-session", SessionUID: "issue-session-dup-uid",
			State: "ready", CreatedAt: model.Now(),
		}
		body, err := json.Marshal(dup)
		require.NoError(t, err)
		require.NoError(t, store.entClient().SessionBinding.Create().
			SetBusinessID(dup.ID).SetRole(dup.Role).SetOwnerID(dup.OwnerID).
			SetGeneration(dup.Generation).SetCreatedAt(dup.CreatedAt).
			SetToken("cap_dup-token-value").SetBody(body).
			SetState(dup.State).Exec(ctx))

		resp := callTool(t, mcppkg.CodeModeToolExecute, map[string]any{"tool": "get_issue"}, map[string]any{mcppkg.CodexThreadMetaKey: "issue-session"})
		require.Equal(t, http.StatusOK, resp.Status)
		require.True(t, resp.Result.IsError)
		require.Contains(t, string(resp.Result.StructuredContent), "failed_precondition")
		require.Contains(t, string(resp.Result.StructuredContent), "multiple active SessionBindings")
	})
}
