package core

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func testStoreConfig(t *testing.T) Config {
	t.Helper()
	config, err := LoadComposeConfig(filepath.Join(t.TempDir(), "core.yaml"), strings.NewReader("{}"))
	require.NoError(t, err)
	return config
}

func TestEventCandidates(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(t.Context(), testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var routerBindingID string
	require.NoError(t, store.db.QueryRowContext(ctx, "SELECT id FROM session_bindings WHERE role='router'").Scan(&routerBindingID))
	require.Equal(t, []eventCandidate{{id: routerBindingID, role: "router"}}, store.eventCandidates(ctx))

	for _, binding := range []struct {
		id, role, owner, state, due, body string
		generation                        int
	}{
		{"old-issue", "issue", "issue-1", "revoked", "", `{}`, 1},
		{"current-issue", "issue", "issue-1", "ready", "", `{}`, 2},
		{"stop-only", "ticket", "ticket-1", "revoked", "", `{"stop":{"status":"requested"}}`, 1},
		{"future", "ticket", "ticket-2", "pending", after(time.Hour), `{}`, 1},
		{"old-ticket", "ticket", "ticket-3", "revoked", "", `{}`, 1},
		{"current-ticket", "ticket", "ticket-3", "ready", "", `{}`, 2},
		{"ready-ticket", "ticket", "ticket-4", "ready", "", `{"stop":{"status":"requested"}}`, 1},
		{"ticket-with-input", "ticket", "ticket-5", "ready", "", `{}`, 1},
		{"sent-issue", "issue", "issue-2", "ready", "", `{}`, 1},
		{"due", "issue", "issue-3", "pending", after(-time.Hour), `{}`, 1},
		{"first-attempt", "issue", "issue-4", "pending", "", `{}`, 1},
		{"finished-stop", "issue", "issue-5", "revoked", "", `{"stop":{"status":"observed"}}`, 1},
	} {
		_, err := store.db.ExecContext(ctx, `INSERT INTO session_bindings
 (id,role,owner_id,state,next_attempt_at,body,generation,created_at,token,spec) VALUES(?,?,?,?,?,?,?,?,?,'{}')`,
			binding.id, binding.role, binding.owner, binding.state, binding.due, binding.body, binding.generation, now(), binding.id)
		require.NoError(t, err)
	}
	_, err = store.db.ExecContext(ctx, "UPDATE session_bindings SET state='ready' WHERE id=?", routerBindingID)
	require.NoError(t, err)
	for _, event := range []struct {
		id, status string
		recipient  eventIdentity
	}{
		{"issue-pending", "pending", eventIdentity{Kind: "issue", IssueID: "issue-1"}},
		{"issue-dispatching", "dispatching", eventIdentity{Kind: "issue", IssueID: "issue-1"}},
		{"retired-input", "dispatching", eventIdentity{Kind: "ticket", TicketID: "old-ticket"}},
		{"ticket-owner-id", "pending", eventIdentity{Kind: "ticket", TicketID: "ticket-3"}},
		{"current-input", "pending", eventIdentity{Kind: "ticket", TicketID: "ticket-4"}},
		{"ticket-retry", "dispatching", eventIdentity{Kind: "ticket", TicketID: "ticket-5"}},
		{"router-input", "dispatching", eventIdentity{Kind: "router"}},
		{"router-queued", "pending", eventIdentity{Kind: "router"}},
		{"settled-input", "sent", eventIdentity{Kind: "issue", IssueID: "issue-2"}},
		{"superseded-input", "superseded", eventIdentity{Kind: "issue", IssueID: "issue-2"}},
		{"wrong-role", "pending", eventIdentity{Kind: "issue", IssueID: "current-ticket"}},
		{"future-input", "pending", eventIdentity{Kind: "ticket", TicketID: "ticket-2"}},
	} {
		_, err = store.db.ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,requires_delivery,delivery_status,sender_kind,sender_id,receiver_kind,receiver_id,created_at) VALUES(?,'context_supplement',1,?,'core','core',?,?,?)`,
			event.id, event.status, event.recipient.Kind, event.recipient.id(), now())
		require.NoError(t, err)
	}

	require.Equal(t, []eventCandidate{
		{id: routerBindingID, role: "router"},
		{id: "current-issue", role: "issue"},
		{id: "stop-only", role: "ticket", stop: true},
		{id: "current-ticket", role: "ticket"},
		{id: "ready-ticket", role: "ticket", stop: true},
		{id: "ticket-with-input", role: "ticket"},
		{id: "due", role: "issue"},
		{id: "first-attempt", role: "issue"},
	}, store.eventCandidates(ctx))

	router := eventCandidate{id: routerBindingID, role: "router"}
	_, err = store.db.ExecContext(ctx, "UPDATE session_bindings SET state='pending',next_attempt_at=? WHERE id=?", after(time.Hour), routerBindingID)
	require.NoError(t, err)
	require.NotContains(t, store.eventCandidates(ctx), router)
	_, err = store.db.ExecContext(ctx, "UPDATE session_bindings SET state='ready',owner_id='other' WHERE id=?", routerBindingID)
	require.NoError(t, err)
	require.NotContains(t, store.eventCandidates(ctx), router)
	_, err = store.db.ExecContext(ctx, "UPDATE session_bindings SET owner_id='',next_attempt_at='' WHERE id=?", routerBindingID)
	require.NoError(t, err)

	_, err = store.db.ExecContext(ctx, "UPDATE internal_events SET delivery_status='sent' WHERE delivery_status IN ('pending','dispatching')")
	require.NoError(t, err)
	require.Equal(t, []eventCandidate{
		{id: "stop-only", role: "ticket", stop: true},
		{id: "ready-ticket", role: "ticket", stop: true},
		{id: "due", role: "issue"},
		{id: "first-attempt", role: "issue"},
	}, store.eventCandidates(ctx))

	rows, err := store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+eventCandidatesSQL, now())
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var plan []string
	for rows.Next() {
		var id, parent, aux int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &aux, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	details := strings.Join(plan, "\n")
	require.NotContains(t, details, "\nSCAN b")
	require.NotContains(t, details, "\nSCAN internal_events")
	for _, access := range []string{
		"session_bindings_pending (next_attempt_at<?)",
		"internal_events_pending (receiver_kind=? AND receiver_id=?)",
		"internal_events_pending (receiver_kind=?)",
		"session_bindings_ready_owner (role=? AND owner_id=?)",
		"SCAN session_bindings USING INDEX session_bindings_stop",
		"SCAN c\nSEARCH b USING INDEX",
	} {
		require.Contains(t, details, access)
	}
}

func TestBindingMatchesIgnoresOnlyConfirmedLiveConfig(t *testing.T) {
	base := resource.SessionSpec{
		RuntimeRef:   "agent",
		Cwd:          "/work",
		SystemPrompt: "role prompt",
		Config:       &runtime.InitialSessionConfig{Model: "initial/model", Effort: "initial/effort", PermissionPreset: agent.PermissionPreset("manualReview")},
		Tools:        &runtime.ToolOptions{RestrictLocal: new(true)},
		MCPServers:   &[]runtime.MCPServer{{Name: "test"}},
	}
	binding := SessionBinding{
		Namespace: "one", Name: "agent", SessionUID: "uid-1", SessionID: "session-1",
	}
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "agent", UID: "uid-1"},
		Spec:     base,
		Status:   resource.SessionStatus{SessionID: "session-1"},
	}
	clone := func(session resource.Session) resource.Session {
		copied := session
		spec := *session.Spec.Config
		copied.Spec.Config = &spec
		return copied
	}
	tests := []struct {
		name     string
		binding  SessionBinding
		session  resource.Session
		expected resource.SessionSpec
		match    bool
	}{
		{name: "confirmed live model and effort", binding: binding, session: func() resource.Session {
			found := clone(session)
			found.Spec.Config.Model = "live/model"
			found.Spec.Config.Effort = "live/effort"
			return found
		}(), expected: base, match: true},
		{name: "unconfirmed live model differs", binding: SessionBinding{Namespace: "one", Name: "agent"}, session: func() resource.Session {
			found := clone(session)
			found.Spec.Config.Model = "live/model"
			return found
		}(), expected: base, match: false},
		{name: "archive visibility differs", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.Archived = true
			return found
		}(), expected: base, match: true},
		{name: "permission preset differs", binding: binding, session: func() resource.Session {
			found := clone(session)
			found.Spec.Config.PermissionPreset = agent.PermissionPreset("fullAccess")
			return found
		}(), expected: base, match: false},
		{name: "system prompt differs", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.SystemPrompt = "other prompt"
			return found
		}(), expected: base, match: false},
		{name: "tools differ", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.Tools = &runtime.ToolOptions{DisableSubagents: new(true)}
			return found
		}(), expected: base, match: false},
		{name: "mcp servers differ", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.MCPServers = &[]runtime.MCPServer{{Name: "other"}}
			return found
		}(), expected: base, match: false},
		{name: "cwd differs", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.Cwd = "/other"
			return found
		}(), expected: base, match: false},
		{name: "runtime ref differs", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.RuntimeRef = "other"
			return found
		}(), expected: base, match: false},
		{name: "additional dirs differ", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.AdditionalDirs = []string{"/other"}
			return found
		}(), expected: base, match: false},
		{name: "namespace differs", binding: binding, session: func() resource.Session {
			found := session
			found.Metadata.Namespace = "other"
			return found
		}(), expected: base, match: false},
		{name: "name differs", binding: binding, session: func() resource.Session {
			found := session
			found.Metadata.Name = "other"
			return found
		}(), expected: base, match: false},
		{name: "uid differs", binding: binding, session: func() resource.Session {
			found := session
			found.Metadata.UID = "uid-2"
			return found
		}(), expected: base, match: false},
		{name: "session id differs", binding: binding, session: func() resource.Session {
			found := session
			found.Status.SessionID = "session-2"
			return found
		}(), expected: base, match: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.match, bindingMatches(test.binding, test.expected, test.session))
		})
	}
	withoutInitialConfig := base
	withoutInitialConfig.Config = nil
	session.Spec.Config = &runtime.InitialSessionConfig{Model: "live/model", Effort: "live/effort"}
	require.True(t, bindingMatches(binding, withoutInitialConfig, session))
	binding.SessionUID = ""
	require.False(t, bindingMatches(binding, withoutInitialConfig, session))
}

func TestTicketSessionReuseRequiresMatchingProfileAndLocation(t *testing.T) {
	previous := SessionBinding{
		ID: "previous", Role: "ticket", SessionID: "native", SessionUID: "uid", Name: "old", Workspace: "/project", Namespace: "issue",
		RuntimeRef: "agent", Model: "model", Effort: "medium",
		Close: &BindingClose{Reusable: true},
	}
	config := testStoreConfig(t)
	config.Sessions.Router.ExecutionProfile = previous.ExecutionProfile
	config.Sessions.Namespace = "routing"
	store, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	tx, err := store.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = store.insertBinding(t.Context(), tx, previous, SessionBinding{})
	require.NoError(t, err)
	remote := &RemoteComputerConfig{}
	for _, tc := range []struct {
		name                      string
		savedRemote, wantedRemote *RemoteComputerConfig
		modify                    func(*SessionBinding)
		legacy                    func(*resource.SessionSpec)
		reuse                     bool
	}{
		{name: "matching location and model", reuse: true},
		{name: "runtime", modify: func(b *SessionBinding) { b.RuntimeRef = "other" }},
		{name: "model", modify: func(b *SessionBinding) { b.Model = "other" }},
		{name: "effort", modify: func(b *SessionBinding) { b.Effort = "" }},
		{name: "native events", modify: func(b *SessionBinding) { b.DisableNativeEvents = true }},
		{name: "workspace", modify: func(b *SessionBinding) { b.Workspace = "/other" }},
		{name: "namespace", modify: func(b *SessionBinding) { b.Namespace = "other" }},
		{name: "matching remote computer", savedRemote: remote, wantedRemote: remote, reuse: true},
		{name: "disables remote computer", savedRemote: remote},
		{name: "additional saved service", legacy: func(spec *resource.SessionSpec) {
			*spec.MCPServers = append(*spec.MCPServers, runtime.MCPServer{Name: "search", Type: runtime.MCPTransportHTTP, URL: "https://search.example.com"})
		}},
		{name: "old business URL", legacy: func(spec *resource.SessionSpec) {
			(*spec.MCPServers)[0].URL = "https://other.example.com/apis/mcp/ticket"
		}},
		{name: "old CUA transport", savedRemote: remote, wantedRemote: remote, legacy: func(spec *resource.SessionSpec) {
			(*spec.MCPServers)[1] = runtime.MCPServer{Name: cuaMCPName, Type: runtime.MCPTransportStdio, Command: "/cua-mcp"}
		}},
		{name: "old local tool policy", savedRemote: remote, wantedRemote: remote, legacy: func(spec *resource.SessionSpec) {
			spec.Tools.RestrictLocal = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := makeSpec(config, previous)
			require.NoError(t, err)
			savedConfig := config
			savedConfig.RemoteComputer = tc.savedRemote
			require.NoError(t, savedConfig.applySessionTools(previous, &spec))
			if tc.legacy != nil {
				tc.legacy(&spec)
			}
			require.NoError(t, putJSON(t.Context(), tx, "UPDATE session_bindings SET spec=?2 WHERE id=?1", spec, previous.ID))
			next := SessionBinding{Role: previous.Role, ExecutionProfile: previous.ExecutionProfile, Workspace: previous.Workspace, Namespace: previous.Namespace, Name: "new"}
			if tc.modify != nil {
				tc.modify(&next)
			}
			wantedConfig := config
			wantedConfig.RemoteComputer = tc.wantedRemote
			saved, err := usePreviousSession(t.Context(), tx, &next, previous, spec.SystemPrompt, wantedConfig)
			require.NoError(t, err)
			require.Equal(t, previous.ID, next.PreviousSessionBindingID)
			if tc.reuse {
				require.NoError(t, wantedConfig.applySessionTools(next, &spec))
				require.Equal(t, &spec, saved)
				require.Equal(t, previous.SessionID, next.SessionID)
				require.Equal(t, previous.SessionUID, next.SessionUID)
				require.Equal(t, previous.Name, next.Name)
				require.True(t, next.ReusedSession)
			} else {
				require.Nil(t, saved)
				require.Empty(t, next.SessionID)
				require.Empty(t, next.SessionUID)
				require.False(t, next.ReusedSession)
				require.Equal(t, "new", next.Name)
			}
		})
	}
}

func TestTicketPreviousBindingWithoutClose(t *testing.T) {
	ctx := t.Context()
	config := testStoreConfig(t)
	store, err := OpenStore(ctx, config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	ticket := Ticket{ID: "ticket", IssueID: "issue", Workspace: "/project", ExecutionProfile: config.Sessions.Issue}
	old := SessionBinding{
		ID: "previous", Generation: 1, State: "revoked", Role: "ticket", OwnerID: ticket.ID, TicketID: ticket.ID,
		IssueID: ticket.IssueID, Workspace: ticket.Workspace, Namespace: issueNamespace(config, ticket.IssueID),
		Name: "original", ExecutionProfile: ticket.ExecutionProfile, CreatedAt: now(),
	}
	_, err = store.insertBinding(ctx, tx, old, SessionBinding{})
	require.NoError(t, err)
	saved, err := previousTicketBinding(ctx, tx, ticket.ID)
	require.NoError(t, err)
	require.False(t, saved.PreparationStarted)
	next := old
	next.ID = "new"
	spec, err := usePreviousSession(ctx, tx, &next, saved, bindingSystemPrompt(next), config)
	require.NoError(t, err)
	require.Nil(t, spec)
	for _, partial := range []struct {
		name, sessionID, sessionUID string
		close                       *BindingClose
	}{
		{"missing uid without close", "session", "", nil},
		{"missing id without close", "", "uid", nil},
		{"missing uid with reusable close", "session", "", &BindingClose{Reusable: true}},
		{"missing id with reusable close", "", "uid", &BindingClose{Reusable: true}},
	} {
		t.Run(partial.name, func(t *testing.T) {
			candidate := saved
			candidate.SessionID, candidate.SessionUID, candidate.Close = partial.sessionID, partial.sessionUID, partial.close
			reopen := old
			reopen.ID = "reopen-" + partial.name
			reused, err := usePreviousSession(ctx, tx, &reopen, candidate, bindingSystemPrompt(reopen), config)
			require.NoError(t, err)
			require.Nil(t, reused)
			require.Equal(t, candidate.ID, reopen.PreviousSessionBindingID)
			require.Empty(t, reopen.SessionID)
			require.Empty(t, reopen.SessionUID)
			require.False(t, reopen.ReusedSession)
		})
	}
	otherOwner := old
	otherOwner.ID, otherOwner.OwnerID, otherOwner.TicketID = "other-ticket", "other", "other"
	reusedOther, err := usePreviousSession(ctx, tx, &otherOwner, SessionBinding{
		ID: old.ID, Role: old.Role, OwnerID: old.OwnerID, SessionID: "session", SessionUID: "uid",
		Workspace: old.Workspace, Namespace: old.Namespace, ExecutionProfile: old.ExecutionProfile,
	}, bindingSystemPrompt(otherOwner), config)
	require.NoError(t, err)
	require.Nil(t, reusedOther)
	require.False(t, otherOwner.ReusedSession)
	old.PreparationStarted = true
	old.SessionID, old.SessionUID = "session", "uid"
	old.Stop = &StopRequest{Status: "dispatching"}
	require.NoError(t, saveBinding(ctx, tx, old))
	require.NoError(t, recoverStops(ctx, tx))
	recovered, err := previousTicketBinding(ctx, tx, ticket.ID)
	require.NoError(t, err)
	require.Equal(t, "unknown", recovered.Stop.Status)
	require.Equal(t, "stop_response_unconfirmed", recovered.Stop.ErrorCode)
	require.Nil(t, recovered.Close)
	changed := ticket
	changed.Workspace = "/other"
	_, err = store.createTicketBinding(ctx, tx, changed, now(), "wrong")
	require.Equal(t, "failed_precondition", errorCode(err))
	current, err := store.createTicketBinding(ctx, tx, ticket, now(), "start")
	require.NoError(t, err)
	require.Equal(t, old.SessionUID, current.SessionUID)
	require.Equal(t, old.SessionID, current.SessionID)
	require.Nil(t, current.Stop)
	require.Equal(t, 2, current.Generation)

	// A pending generation can retire before it ever reaches massd.
	current.State = "revoked"
	require.NoError(t, saveBinding(ctx, tx, current))
	last, err := store.createTicketBinding(ctx, tx, ticket, now(), "last")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	server := &Server{store: store, config: config}
	for _, b := range []SessionBinding{old, current, last} {
		require.NoError(t, server.capabilityFile(b, b.ID))
	}
	_, original, _, err := store.bindingCredentials(ctx, old.ID)
	require.NoError(t, err)
	owner, _, err := server.credentialOwner(ctx, last, resource.Session{
		Metadata: resource.Metadata{Namespace: old.Namespace, Name: old.Name, UID: old.SessionUID},
		Spec:     original, Status: resource.SessionStatus{SessionID: old.SessionID},
	})
	require.NoError(t, err)
	require.Equal(t, old.ID, owner.ID)
	require.NoError(t, server.removeRetiredCredentials(ctx, last))
	require.NoError(t, server.removeRetiredCredentials(ctx, current))
	require.NoFileExists(t, config.credentialPath(old))
	require.NoFileExists(t, config.credentialPath(current))
	require.FileExists(t, config.credentialPath(last))
}

func TestRoleSessionMCPServers(t *testing.T) {
	config := testStoreConfig(t)
	config.ExternalURL = "https://core.example.com/"
	thirdParty := runtime.MCPServer{Name: "search", Type: runtime.MCPTransportHTTP, URL: "https://search.example.com"}
	for _, role := range []string{"router", "issue", "ticket"} {
		t.Run(role, func(t *testing.T) {
			binding := SessionBinding{ID: role + "-binding", Role: role, Namespace: "test", Name: role, Generation: 1}
			var spec resource.SessionSpec
			spec.MCPServers = &[]runtime.MCPServer{thirdParty, {Name: "superagent-ticket"}, {Name: "superagent-router"}, {Name: "superagent-issue"}, {Name: "cua-mcp"}}
			require.NoError(t, config.applySessionTools(binding, &spec))
			require.True(t, config.matchesSessionTools(binding, spec))
			require.Len(t, *spec.MCPServers, 1)
			server := (*spec.MCPServers)[0]
			require.Equal(t, "superagent-"+role, server.Name)
			require.Equal(t, "https://core.example.com/apis/mcp/"+role, server.URL)
			require.Equal(t, config.credentialPath(binding), server.Headers[0].ValueFrom.FileKeyRef.Path)
			defaults := runtime.SessionDefaults{MCPServers: &[]runtime.MCPServer{{Name: server.Name, Type: runtime.MCPTransportHTTP, URL: "https://other.example.com"}, thirdParty}}
			effective := defaults.ResolveSessionSpec(spec.SessionSpec)
			require.Equal(t, []runtime.MCPServer{server, thirdParty}, *effective.MCPServers)
			binding.Generation++
			require.False(t, config.matchesSessionTools(binding, spec))
		})
	}
	_, err := makeSpec(config, SessionBinding{Role: "unknown"})
	require.Error(t, err)
}

func TestMCPOriginDefaultsToLoopback(t *testing.T) {
	config := Config{Listen: "0.0.0.0:24370"}
	endpoint, err := config.mcpOrigin()
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:24370", endpoint)
}

func TestMarkdownPromptRouterRestart(t *testing.T) {
	config := testStoreConfig(t)
	config.ExternalURL = "https://core.example.com"
	store, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	receipt, err := store.SubmitTriggerMessage(t.Context(), Source{Source: "test", AccountID: "test"}, SubmitTriggerMessageRequest{
		OperationID: "submit-saved-message",
		Message: TriggerMessage{
			SourceMessageID: "saved-message",
			ThreadID:        "saved-thread",
			Content:         []events.ContentBlock{events.Text("saved message")},
		},
	})
	require.NoError(t, err)
	tx, err := store.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	var binding SessionBinding
	require.NoError(t, readJSON(t.Context(), tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
	var spec resource.SessionSpec
	require.NoError(t, readJSON(t.Context(), tx, "SELECT spec FROM session_bindings WHERE id=?", &spec, binding.ID))
	require.Len(t, *spec.MCPServers, 1)
	require.Equal(t, runtime.MCPTransportHTTP, (*spec.MCPServers)[0].Type)
	require.Equal(t, "https://core.example.com/apis/mcp/router", (*spec.MCPServers)[0].URL)
	require.Equal(t, agent.PermissionPresetFullAccess, spec.Config.PermissionPreset)
	require.Equal(t, &runtime.ToolOptions{Elicitation: new(false)}, spec.Tools)
	require.Contains(t, spec.SystemPrompt, "deduplicate by event_id")
	_, err = tx.ExecContext(t.Context(), "UPDATE internal_events SET created_at=? WHERE event_id=?", time.Now().Add(-time.Minute).Format(time.RFC3339Nano), receipt.EventID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, store.Close())

	reopened, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	tx, err = reopened.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	var saved resource.SessionSpec
	require.NoError(t, readJSON(t.Context(), tx, "SELECT spec FROM session_bindings WHERE id=?", &saved, binding.ID))
	require.Equal(t, spec, saved)
	require.NoError(t, tx.Rollback())
	batch, err := reopened.selectInternalBatch(t.Context(), binding)
	require.NoError(t, err)
	require.Len(t, batch.input.Content, 1)
	text := batch.input.Content[0].Text.Text
	require.Contains(t, text, receipt.EventID)
	require.Contains(t, text, receipt.MessageID)
	require.Contains(t, text, "saved message")
	require.Contains(t, text, "# Router")
}

func TestInternalBatchRejectsMissingBinding(t *testing.T) {
	store, err := OpenStore(t.Context(), testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	batch, err := store.selectInternalBatch(t.Context(), SessionBinding{ID: "missing", Role: "router"})
	var rejection *Error
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, "stale_binding", rejection.Code)
	require.Empty(t, batch)
}

func TestClaudeRouterReplacementRespectsInputAndOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, pendingState, wantError string
		changeBinding                 func(*SessionBinding)
		changeAttempt                 func(*SessionBinding)
	}{
		{name: "one successor under concurrent retries", pendingState: "pending"},
		{name: "unconfirmed input stays with original authority", pendingState: "dispatching"},
		{
			name: "unconfirmed previous owner", pendingState: "pending", wantError: "stale_binding",
			changeBinding: func(b *SessionBinding) { b.PreviousOwnerUnknown = true },
		},
		{
			name: "different recovery operation", pendingState: "pending", wantError: "stale_binding",
			changeAttempt: func(b *SessionBinding) { b.Recovery.ID = "different" },
		},
		{
			name: "different native identity", pendingState: "pending", wantError: "stale_binding",
			changeAttempt: func(b *SessionBinding) { b.SessionUID = "different-uid" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			config := testStoreConfig(t)
			store, err := OpenStore(t.Context(), config, TelemetryOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			tx, err := store.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer tx.Rollback()
			var binding SessionBinding
			require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
			binding.SessionID, binding.SessionUID, binding.RuntimeType = "native", "uid", "claude"
			binding.Recovery = &Recovery{ID: "pending", Status: "observing", SessionID: binding.SessionID, SessionUID: binding.SessionUID}
			if tc.changeBinding != nil {
				tc.changeBinding(&binding)
			}
			require.NoError(t, putJSON(ctx, tx, "UPDATE session_bindings SET body=?2 WHERE id=?1", binding, binding.ID))
			for _, id := range []string{"uncertain-or-pending", "already-sent"} {
				require.NoError(t, enqueueInternalEvent(ctx, tx, internalEvent{
					ID: id, Kind: routeRequestKind,
					Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "router"},
					Refs: []EventReference{{Kind: messageRefKind, ID: "mass-m1"}},
				}))
			}
			_, err = tx.ExecContext(ctx, "UPDATE internal_events SET delivery_status=?, attempts=json_array(json_object('bindingId',?)) WHERE event_id='uncertain-or-pending'", tc.pendingState, binding.ID)
			require.NoError(t, err)
			_, err = tx.ExecContext(ctx, "UPDATE internal_events SET delivery_status='sent' WHERE event_id='already-sent'")
			require.NoError(t, err)
			require.NoError(t, tx.Commit())

			if tc.changeAttempt != nil {
				tc.changeAttempt(&binding)
			}
			release := BindingClose{At: now(), ResourceVersion: "released", Method: resource.SessionReasonRecoveryMissing}
			if tc.wantError != "" {
				require.Equal(t, tc.wantError, errorCode(store.replaceSession(ctx, binding, binding.Generation, release)))
			} else {
				results := make(chan string, 2)
				var workers sync.WaitGroup
				for range 2 {
					workers.Go(func() { results <- errorCode(store.replaceSession(ctx, binding, binding.Generation, release)) })
				}
				workers.Wait()
				require.ElementsMatch(t, []string{"", "stale_binding"}, []string{<-results, <-results})
			}

			var count int
			require.NoError(t, store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM session_bindings WHERE role='router'").Scan(&count))
			if tc.wantError != "" {
				require.Equal(t, 1, count)
			} else {
				require.Equal(t, 2, count)
				var next SessionBinding
				read, err := store.db.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer read.Rollback()
				require.NoError(t, readJSON(ctx, read, "SELECT body FROM session_bindings WHERE role='router' AND state='pending'", &next))
				require.NoError(t, read.Commit())
				require.Equal(t, binding.Generation+1, next.Generation)
				require.Equal(t, binding.ID, next.PreviousSessionBindingID)
				require.Empty(t, next.SessionID)
				require.False(t, next.ReusedSession)
			}
			var status string
			require.NoError(t, store.db.QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='uncertain-or-pending'").Scan(&status))
			if tc.pendingState == "dispatching" {
				require.Equal(t, "superseded", status)
			} else {
				require.Equal(t, tc.pendingState, status)
			}
			require.NoError(t, store.db.QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='already-sent'").Scan(&status))
			require.Equal(t, "sent", status)
		})
	}
}

func TestInternalEventRouterPreparationRetainsPriorUnsettledDispatch(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var binding SessionBinding
	require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
	binding.State = "ready"
	binding.SessionID, binding.SessionUID = "native", "uid"
	require.NoError(t, saveBinding(ctx, tx, binding))
	for _, id := range []string{"previously-dispatched", "first-attempt"} {
		require.NoError(t, enqueueInternalEvent(ctx, tx, internalEvent{
			ID: id, Kind: "binding_recovered",
			Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "router"},
			InternalInfo: json.RawMessage(`{}`),
		}))
	}
	_, err = tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='dispatching',
 attempts=json_array(json_object('id','old','bindingId',?,'sessionId',?,'sessionUid',?,'inputHash','digest'))
 WHERE event_id='previously-dispatched'`, binding.ID, binding.SessionID, binding.SessionUID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "UPDATE internal_events SET created_at=?", after(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	batch, err := store.selectInternalBatch(ctx, binding)
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	require.Equal(t, "first-attempt", batch.items[0].ID)
	err = store.admitInternalBatch(ctx, binding, batch, "attempt-1")
	require.NoError(t, err)
	err = store.admitInternalBatch(ctx, binding, batch, "stale-attempt")
	require.Error(t, err)
	require.NoError(t, store.finishInternalBatch(ctx, batch, Attempt{ID: "attempt-1", Status: "pending", ErrorCode: "unavailable"}))
	require.NoError(t, store.finishInternalBatch(ctx, batch, Attempt{ID: "stale-attempt", Status: "delivered"}))
	var previous, first string
	require.NoError(t, store.db.QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='previously-dispatched'").Scan(&previous))
	require.NoError(t, store.db.QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='first-attempt'").Scan(&first))
	require.Equal(t, "dispatching", previous)
	require.Equal(t, "pending", first)
}
