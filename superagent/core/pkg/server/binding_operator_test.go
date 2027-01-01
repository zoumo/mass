package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

const bindingOperatorToken = "operator-for-binding-test"

func operatorBindingFixture(t *testing.T, online bool) (*Server, *bindingCreationPeer, sessionpkg.SessionBinding) {
	t.Helper()
	ctx := t.Context()
	config := testStoreConfig(t)
	peer := newBindingCreationPeer(t, &config)
	server, _ := openCreationRecoveryStore(t, config)
	server.credentials.adminToken = bindingOperatorToken
	t.Cleanup(func() { require.NoError(t, server.store.Close()) })
	tx, err := server.store.beginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	at, workspace := model.Now(), t.TempDir()
	ticketStatus := "pending"
	if online {
		ticketStatus = "active"
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,created_at,updated_at,creation_key)
 VALUES ('issue',NULL,'Issue',?1,'active',1,?2,?2,'issue'),('ticket','mass-i1','Ticket',?1,?3,4,?2,?2,'ticket')`, workspace, at, ticketStatus)
	require.NoError(t, err)
	ticket, err := ticketpkg.Read(ctx, tx, "mass-i1-t2")
	require.NoError(t, err)
	b, err := server.store.createTicketBinding(ctx, tx, ticket, sessionpkg.ExecutionProfile{RuntimeRef: "claude", Model: "model-a", Effort: "low"})
	require.NoError(t, err)
	if online {
		spec, err := makeSpec(config, b)
		require.NoError(t, err)
		b.State, b.PreparationStarted = "ready", true
		b.SessionID, b.SessionUID = "native", b.Namespace+"/"+b.Name
		b.RuntimeUID, b.RuntimeVersion, b.RuntimeGeneration = "runtime-uid", "1", 1
		b.CreationDigest, b.IdentityDigest = sessionpkg.SpecDigest(spec, false), sessionpkg.SpecDigest(spec, true)
		require.NoError(t, saveBinding(ctx, tx, b))
		peer.mu.Lock()
		peer.sessions[b.Namespace+"/"+b.Name] = resource.Session{
			Metadata: resource.Metadata{Namespace: b.Namespace, Name: b.Name, UID: b.SessionUID, ResourceVersion: "1", Generation: 1},
			Spec:     spec,
			Status:   resource.SessionStatus{NativeID: b.SessionID, State: "idle", AppliedGeneration: 1, RuntimeGeneration: 1},
		}
		peer.mu.Unlock()
	}
	require.NoError(t, tx.Commit())
	return server, peer, b
}

func bindingOperatorRequest(t *testing.T, handler http.Handler, method, id, route, body, token, origin string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, coreResourcePrefix+"session-bindings/"+id+route, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func checkBindingOperatorResponse[T any](t *testing.T, response *httptest.ResponseRecorder, status int) T {
	t.Helper()
	require.Equal(t, status, response.Code, response.Body.String())
	var value T
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &value))
	return value
}

func TestOperatorUnassignedBindingConfigAndReplacement(t *testing.T) {
	server, peer, original := operatorBindingFixture(t, false)
	handler := server.newHTTPAPI().router
	request := func(method, route, body string) *httptest.ResponseRecorder {
		return bindingOperatorRequest(t, handler, method, original.ID, route, body, bindingOperatorToken, "")
	}
	const update = `{"expectedConfigRevision":1,"model":"model-b"}`
	for _, route := range []struct{ method, path string }{
		{http.MethodPatch, "/config"}, {http.MethodPost, "/replacements"},
	} {
		noCredential := bindingOperatorRequest(t, handler, route.method, original.ID, route.path, update, "", "")
		require.Equal(t, http.StatusUnauthorized, noCredential.Code)
		_, roleToken, err := server.store.bindingCredentials(t.Context(), original.ID)
		require.NoError(t, err)
		roleCredential := bindingOperatorRequest(t, handler, route.method, original.ID, route.path, update, roleToken, "")
		require.Equal(t, http.StatusUnauthorized, roleCredential.Code)
		browser := bindingOperatorRequest(t, handler, route.method, original.ID, route.path, update, bindingOperatorToken, "http://example.com")
		require.Equal(t, http.StatusForbidden, browser.Code)
	}
	for _, invalid := range []string{
		`{"expectedConfigRevision":1,"model":"model-b","effort":"low"}`,
		`{"expectedConfigRevision":1,"model":"model-b","effort":null}`,
		`{"expectedConfigRevision":1,"runtimeRef":"codex"}`,
		`{"expectedConfigRevision":1}`, `{"model":"model-b"}`, `{"expectedConfigRevision":1,"model":""}`,
	} {
		response := request(http.MethodPatch, "/config", invalid)
		require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	}
	patched := checkBindingOperatorResponse[bindingConfigResult](t, request(http.MethodPatch, "/config", update), http.StatusOK)
	require.Equal(t, bindingConfigResult{BindingID: original.ID, Config: sessionpkg.BindingConfig{Model: "model-b", Effort: "low"}, ConfigRevision: 2}, patched)
	require.Equal(t, http.StatusConflict, request(http.MethodPatch, "/config", update).Code)
	same := checkBindingOperatorResponse[bindingConfigResult](t,
		request(http.MethodPatch, "/config", `{"expectedConfigRevision":2,"model":"model-b"}`), http.StatusOK)
	require.Equal(t, patched, same)
	detail := checkBindingOperatorResponse[sessionpkg.SessionBinding](t, request(http.MethodGet, "", ""), http.StatusOK)
	require.Equal(t, original.RuntimeRef, detail.RuntimeRef)
	require.Equal(t, patched.Config, detail.Config)
	require.Equal(t, patched.ConfigRevision, detail.ConfigRevision)
	require.Equal(t, "unassigned", detail.State)
	require.Empty(t, detail.SessionUID)
	workspace := checkBindingOperatorResponse[sessionWorkspaceEntry](t,
		request(http.MethodGet, "?view=workspace", ""), http.StatusOK)
	require.Equal(t, detail.OwnerID, workspace.OwnerID)
	require.Equal(t, detail.IssueID, workspace.IssueID)
	require.Equal(t, detail.RuntimeRef, workspace.RuntimeRef)
	require.Equal(t, "unassigned", workspace.State)
	require.True(t, workspace.Current)
	require.Equal(t, patched.Config, workspace.Config)
	require.Equal(t, patched.ConfigRevision, workspace.ConfigRevision)
	require.Empty(t, workspace.SessionID)
	listRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet, coreResourcePrefix+"session-bindings?view=workspace&role=ticket", nil)
	listResponse := httptest.NewRecorder()
	handler.ServeHTTP(listResponse, listRequest)
	list := checkBindingOperatorResponse[model.Page](t, listResponse, http.StatusOK)
	require.Len(t, list.Items, 1)
	var listed sessionWorkspaceEntry
	require.NoError(t, json.Unmarshal(list.Items[0], &listed))
	require.Equal(t, workspace, listed)

	const replacement = `{"operationId":"swap","expectedConfigRevision":2,"runtimeRef":"codex","config":{"model":"model-c","effort":"high"}}`
	first := checkBindingOperatorResponse[bindingReplacementResult](t, request(http.MethodPost, "/replacements", replacement), http.StatusOK)
	require.Equal(t, "completed", first.Status)
	require.Equal(t, original.ID, first.BindingID)
	require.Equal(t, original.Generation+1, first.ReplacementGeneration)
	replay := checkBindingOperatorResponse[bindingReplacementResult](t, request(http.MethodPost, "/replacements", replacement), http.StatusOK)
	require.Equal(t, first, replay)
	conflict := request(http.MethodPost, "/replacements", strings.Replace(replacement, "model-c", "model-d", 1))
	require.Equal(t, http.StatusConflict, conflict.Code)
	require.Equal(t, http.StatusConflict, request(http.MethodPatch, "/config", `{"expectedConfigRevision":2,"model":"model-d"}`).Code)

	retired, token, err := server.store.bindingCredentials(t.Context(), original.ID)
	require.NoError(t, err)
	require.Equal(t, "revoked", retired.State)
	next, nextToken, err := server.store.bindingCredentials(t.Context(), first.ReplacementBindingID)
	require.NoError(t, err)
	require.NotEqual(t, token, nextToken)
	require.Equal(t, "unassigned", next.State)
	require.Equal(t, "codex", next.RuntimeRef)
	require.Equal(t, sessionpkg.BindingConfig{Model: "model-c", Effort: "high"}, next.Config)
	require.Equal(t, 1, next.ConfigRevision)
	require.Empty(t, next.SessionUID)
	require.NoFileExists(t, server.config.credentialPath(next))
	var revision, eventCount int
	require.NoError(t, server.store.database().QueryRowContext(t.Context(), "SELECT revision FROM work_items WHERE id=?", original.OwnerID).Scan(&revision))
	require.Equal(t, 4, revision)
	require.NoError(t, server.store.database().QueryRowContext(t.Context(), "SELECT count(*) FROM internal_events").Scan(&eventCount))
	require.Zero(t, eventCount)
	peer.mu.Lock()
	defer peer.mu.Unlock()
	require.Zero(t, peer.creates+peer.configCalls+peer.closes)
}

func TestOperatorReplacementRejectsNullConfigFields(t *testing.T) {
	server, peer, original := operatorBindingFixture(t, false)
	handler := server.newHTTPAPI().router
	ctx := t.Context()
	readTicket := func(t *testing.T) ticketpkg.Ticket {
		t.Helper()
		tx, err := server.store.beginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		ticket, err := ticketpkg.Read(ctx, tx, original.OwnerID)
		require.NoError(t, err)
		return ticket
	}
	ticketBefore := readTicket(t)
	request := func(config string) *httptest.ResponseRecorder {
		body := `{"operationId":"swap","expectedConfigRevision":1,"config":` + config + `}`
		return bindingOperatorRequest(t, handler, http.MethodPost, original.ID, "/replacements", body, bindingOperatorToken, "")
	}
	for _, invalid := range []struct{ name, config string }{
		{"null-model", `{"model":null,"effort":"low"}`},
		{"null-effort", `{"model":"model-b","effort":null}`},
		{"null-before-duplicate", `{"model":null,"model":"model-b"}`},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			response := checkBindingOperatorResponse[struct {
				Error model.Error `json:"error"`
			}](t, request(invalid.config), http.StatusBadRequest)
			require.Equal(t, "invalid_argument", response.Error.Code)
			current, _, err := server.store.bindingCredentials(ctx, original.ID)
			require.NoError(t, err)
			require.Equal(t, original, current)
			require.Equal(t, ticketBefore, readTicket(t))
			var bindings, operations int
			require.NoError(t, server.store.database().QueryRowContext(ctx, `SELECT count(*) FROM session_bindings WHERE role='ticket' AND owner_id=?`, original.OwnerID).Scan(&bindings))
			require.Equal(t, 1, bindings)
			require.NoError(t, server.store.database().QueryRowContext(ctx, `SELECT count(*) FROM session_bindings, json_each(recovery_operations)`).Scan(&operations))
			require.Zero(t, operations)
		})
	}
	receipt := checkBindingOperatorResponse[bindingReplacementResult](t, request(`{"model":"","effort":""}`), http.StatusOK)
	next, _, err := server.store.bindingCredentials(ctx, receipt.ReplacementBindingID)
	require.NoError(t, err)
	require.Equal(t, original.Generation+1, next.Generation)
	require.Equal(t, sessionpkg.BindingConfig{}, next.Config)
	peer.mu.Lock()
	defer peer.mu.Unlock()
	require.Zero(t, peer.creates+peer.configCalls+peer.closes)
}

func TestOperatorOnlineBindingConfigAndUnknownRestart(t *testing.T) {
	server, peer, original := operatorBindingFixture(t, true)
	handler := server.newHTTPAPI().router
	request := func(method, route, body string) *httptest.ResponseRecorder {
		return bindingOperatorRequest(t, handler, method, original.ID, route, body, bindingOperatorToken, "")
	}
	peer.mu.Lock()
	peer.afterConfig = func(observed resource.Session) resource.Session {
		config := *observed.Spec.Config
		config.Model = "externally-updated"
		observed.Spec.Config = &config
		observed.Metadata.ResourceVersion = "external-change"
		return observed
	}
	peer.mu.Unlock()
	patched := checkBindingOperatorResponse[bindingConfigResult](t,
		request(http.MethodPatch, "/config", `{"expectedConfigRevision":1,"effort":"high"}`), http.StatusOK)
	require.Equal(t, sessionpkg.BindingConfig{Model: "externally-updated", Effort: "high"}, patched.Config)
	require.Equal(t, 2, patched.ConfigRevision)
	detail := checkBindingOperatorResponse[sessionpkg.SessionBinding](t, request(http.MethodGet, "", ""), http.StatusOK)
	require.Empty(t, detail.SessionUID)
	require.Equal(t, original.SessionID, detail.SessionID)
	require.Equal(t, original.Generation, detail.Generation)
	require.Equal(t, original.RuntimeRef, detail.RuntimeRef)
	var revision int
	require.NoError(t, server.store.database().QueryRowContext(t.Context(), "SELECT revision FROM work_items WHERE id=?", original.OwnerID).Scan(&revision))
	require.Equal(t, 4, revision)

	peer.mu.Lock()
	peer.afterConfig = nil
	peer.mu.Unlock()
	const update = `{"expectedConfigRevision":2,"model":"next-model"}`
	for _, failure := range []string{"unsupported", "native_rejected"} {
		peer.mu.Lock()
		peer.configFault = failure
		peer.mu.Unlock()
		require.Equal(t, http.StatusConflict, request(http.MethodPatch, "/config", update).Code)
		detail = checkBindingOperatorResponse[sessionpkg.SessionBinding](t, request(http.MethodGet, "", ""), http.StatusOK)
		require.Equal(t, patched.Config, detail.Config)
		require.Equal(t, patched.ConfigRevision, detail.ConfigRevision)
		require.Nil(t, detail.ConfigChange)
	}
	peer.mu.Lock()
	peer.configFault = "timeout"
	peer.mu.Unlock()
	pending := checkBindingOperatorResponse[bindingConfigResult](t, request(http.MethodPatch, "/config", update), http.StatusAccepted)
	require.Equal(t, patched.Config, pending.Config)
	require.Equal(t, patched.ConfigRevision, pending.ConfigRevision)
	require.NotNil(t, pending.ConfigChange)
	require.Equal(t, "outcome_unknown", pending.ConfigChange.Status)
	workspace := checkBindingOperatorResponse[sessionWorkspaceEntry](t,
		request(http.MethodGet, "?view=workspace", ""), http.StatusOK)
	require.Equal(t, patched.Config, workspace.Config)
	require.Equal(t, patched.ConfigRevision, workspace.ConfigRevision)
	require.Equal(t, original.Generation, workspace.Generation)
	require.NotNil(t, workspace.ConfigChange)
	require.Equal(t, "outcome_unknown", workspace.ConfigChange.Status)
	require.Equal(t, "next-model", workspace.ConfigChange.Value)
	require.Empty(t, workspace.ConfigChange.NextCheckAt)
	require.Equal(t, http.StatusConflict, request(http.MethodPatch, "/config", update).Code)

	require.NoError(t, server.store.Close())
	restarted, _ := openCreationRecoveryStore(t, server.config)
	server.store = restarted.store
	require.NoError(t, server.store.resetReadyBindings(t.Context()))
	due := func() {
		t.Helper()
		_, err := server.store.database().ExecContext(t.Context(), `UPDATE session_bindings
 SET body=json_set(body,'$.configChange.nextCheckAt','') WHERE id=?`, original.ID)
		require.NoError(t, err)
		server.coordinateBinding(t.Context(), bindingAttempt{id: original.ID}, allEventSequences)
	}
	due()
	detail = checkBindingOperatorResponse[sessionpkg.SessionBinding](t, request(http.MethodGet, "", ""), http.StatusOK)
	require.Equal(t, pending.ConfigChange.ID, detail.ConfigChange.ID)
	require.Equal(t, pending.Config, detail.Config)
	key := original.Namespace + "/" + original.Name
	peer.mu.Lock()
	observed := peer.sessions[key]
	config := *observed.Spec.Config
	config.Model = "next-model"
	observed.Spec.Config = &config
	peer.sessions[key] = observed
	peer.mu.Unlock()
	due()
	confirmed := checkBindingOperatorResponse[sessionpkg.SessionBinding](t, request(http.MethodGet, "", ""), http.StatusOK)
	require.Nil(t, confirmed.ConfigChange)
	require.Equal(t, sessionpkg.BindingConfig{Model: "next-model", Effort: "high"}, confirmed.Config)
	require.Equal(t, 3, confirmed.ConfigRevision)
	require.Empty(t, confirmed.SessionUID)
	require.Equal(t, original.SessionID, confirmed.SessionID)
	peer.mu.Lock()
	defer peer.mu.Unlock()
	require.Equal(t, 4, peer.configCalls)
}

func TestOperatorReplacementIsolatesAndKeepsInputHistory(t *testing.T) {
	server, peer, original := operatorBindingFixture(t, true)
	handler := server.newHTTPAPI().router
	const replace = `{"operationId":"takeover","expectedConfigRevision":1,"runtimeRef":"claude-new","config":{"model":"model-c","effort":"high"}}`
	_, err := server.store.database().ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES ('input-unknown','ticket_session_started','issue','mass-i1','ticket','mass-i1-t2',?,1,'dispatching',?)`,
		model.Now(), `[{"id":"unsettled","bindingId":"`+original.ID+`","sessionId":"native","sessionUid":"`+original.SessionUID+`"}]`)
	require.NoError(t, err)
	refused := bindingOperatorRequest(t, handler, http.MethodPost, original.ID, "/replacements", replace, bindingOperatorToken, "")
	require.Equal(t, http.StatusConflict, refused.Code, refused.Body.String())
	require.Contains(t, refused.Body.String(), "acknowledge")

	peer.mu.Lock()
	peer.configFault = "timeout"
	peer.mu.Unlock()
	unknown := bindingOperatorRequest(t, handler, http.MethodPatch, original.ID, "/config", `{"expectedConfigRevision":1,"model":"late-model"}`, bindingOperatorToken, "")
	checkBindingOperatorResponse[bindingConfigResult](t, unknown, http.StatusAccepted)
	stale, _, err := server.store.bindingCredentials(t.Context(), original.ID)
	require.NoError(t, err)
	paused, release := make(chan struct{}), make(chan struct{})
	peer.mu.Lock()
	peer.beforeClose = func() {
		close(paused)
		select {
		case <-release:
		case <-t.Context().Done():
		}
	}
	peer.mu.Unlock()
	checked := strings.TrimSuffix(replace, "}") + `,"reconciliation":"Reviewed original history","acceptPossibleDuplicate":true}`
	first, duplicate := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() {
		first <- bindingOperatorRequest(t, handler, http.MethodPost, original.ID, "/replacements", checked, bindingOperatorToken, "")
	}()
	select {
	case <-paused:
	case <-time.After(4 * time.Second):
		t.Fatal("original Session close not attempted")
	}
	busy := bindingOperatorRequest(t, handler, http.MethodPost, original.ID, "/replacements",
		strings.Replace(checked, "takeover", "other", 1), bindingOperatorToken, "")
	require.Equal(t, http.StatusConflict, busy.Code)
	_, err = server.store.database().ExecContext(t.Context(), "UPDATE work_items SET title='Updated',revision=revision+1 WHERE id=?", original.OwnerID)
	require.NoError(t, err)
	go func() {
		duplicate <- bindingOperatorRequest(t, handler, http.MethodPost, original.ID, "/replacements", checked, bindingOperatorToken, "")
	}()
	close(release)
	receipt := checkBindingOperatorResponse[bindingReplacementResult](t, <-first, http.StatusOK)
	require.Equal(t, receipt, checkBindingOperatorResponse[bindingReplacementResult](t, <-duplicate, http.StatusOK))
	next, _, err := server.store.bindingCredentials(t.Context(), receipt.ReplacementBindingID)
	require.NoError(t, err)
	require.Equal(t, "claude-new", next.RuntimeRef)
	require.Equal(t, sessionpkg.BindingConfig{Model: "model-c", Effort: "high"}, next.Config)
	require.Equal(t, original.Generation+1, next.Generation)
	require.Equal(t, original.ID, next.PreviousSessionBindingID)
	retired, _, err := server.store.bindingCredentials(t.Context(), original.ID)
	require.NoError(t, err)
	require.Equal(t, "revoked", retired.State)
	require.Equal(t, original.SessionUID, retired.SessionUID)
	require.Nil(t, retired.ConfigChange)
	require.NotNil(t, retired.Close)
	late := sessionpkg.BindingConfig{Model: "late-model"}
	_, err = server.store.finishConfigChange(t.Context(), stale, &late)
	require.Equal(t, "stale_binding", errorCode(err))
	var delivery string
	var revision int
	require.NoError(t, server.store.database().QueryRowContext(t.Context(), "SELECT delivery_status FROM internal_events WHERE event_id='input-unknown'").Scan(&delivery))
	require.Equal(t, "superseded", delivery)
	require.NoError(t, server.store.database().QueryRowContext(t.Context(), "SELECT revision FROM work_items WHERE id=?", original.OwnerID).Scan(&revision))
	require.Equal(t, 5, revision)
	peer.mu.Lock()
	defer peer.mu.Unlock()
	require.Equal(t, 1, peer.closes)
}

func TestOperatorOfflineReplacementUsesObservedConfig(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		name := "inherit"
		if explicit {
			name = "replace-unavailable-model"
		}
		t.Run(name, func(t *testing.T) {
			server, peer, original := operatorBindingFixture(t, true)
			key := original.Namespace + "/" + original.Name
			peer.mu.Lock()
			observed := peer.sessions[key]
			config := *observed.Spec.Config
			config.Model = "model-withdrawn"
			observed.Spec.Config = &config
			observed.Metadata.ResourceVersion = "external-change"
			observed.Status.State, observed.Status.Reason = "offline", resource.SessionReasonOwnerReleased
			peer.sessions[key] = observed
			peer.mu.Unlock()

			body := `{"operationId":"offline-replace","expectedConfigRevision":1}`
			expected := sessionpkg.BindingConfig{Model: "model-withdrawn", Effort: "low"}
			if explicit {
				body = `{"operationId":"offline-replace","expectedConfigRevision":1,"config":{"model":"supported","effort":"high"}}`
				expected = sessionpkg.BindingConfig{Model: "supported", Effort: "high"}
			}
			response := bindingOperatorRequest(t, server.newHTTPAPI().router, http.MethodPost, original.ID, "/replacements", body, bindingOperatorToken, "")
			receipt := checkBindingOperatorResponse[bindingReplacementResult](t, response, http.StatusOK)
			next, _, err := server.store.bindingCredentials(t.Context(), receipt.ReplacementBindingID)
			require.NoError(t, err)
			require.Equal(t, expected, next.Config)
			peer.mu.Lock()
			defer peer.mu.Unlock()
			require.Zero(t, peer.creates+peer.configCalls+peer.closes)
		})
	}
}
