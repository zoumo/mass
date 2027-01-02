package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

type offlineCreateRecovery struct {
	readback resource.SessionRef
	resumes  []resource.SessionRef
	retryAt  time.Time
	onRetry  func()
}

type bindingCreationPeer struct {
	mu           sync.Mutex
	sessions     map[string]resource.Session
	creates      int
	closes       int
	inputs       int
	prompts      []runtime.Input
	beforeCreate func()
	loseCreate   bool
	failReadback bool
	loseClose    bool
	onClose      context.CancelFunc
	configCalls  int
	configFault  string
	afterConfig  func(resource.Session) resource.Session
	beforeClose  func()

	offlineCreate *offlineCreateRecovery
	acceptPrompts bool
	promptTargets []resource.SessionRef
}

func newBindingCreationPeer(t *testing.T, cfg *Config) *bindingCreationPeer {
	t.Helper()
	peer := &bindingCreationPeer{sessions: make(map[string]resource.Session)}
	upgrader := websocket.Upgrader{}
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					Metadata     resource.Metadata                  `json:"metadata"`
					Spec         rpcwire.SessionSpecV7              `json:"spec"`
					Content      []agent.ContentBlock               `json:"content"`
					PromptID     string                             `json:"promptId"`
					SessionRef   resource.SessionRef                `json:"sessionRef"`
					Precondition *resource.SessionClosePrecondition `json:"precondition"`
					Change       runtime.ConfigChange               `json:"change"`
				} `json:"params"`
			}
			if conn.ReadJSON(&req) != nil {
				return
			}
			peer.mu.Lock()
			var result any
			var failure, reason string
			var receipt *rpcwire.ConfigReceipt
			ref := req.Params.SessionRef
			switch req.Method {
			case "initialize":
				result = rpcwire.Initialized{ProtocolVersion: rpcwire.Version, ServerInfo: rpcwire.PeerInfo{Name: rpcwire.ServerName, Version: "test"}}
			case "runtime/get":
				result = resource.Runtime{
					Metadata: resource.Metadata{UID: "runtime-uid", ResourceVersion: "1", Generation: 1},
					Spec:     resource.RuntimeSpec{Type: "claude", Config: runtime.Config{}},
					Status:   resource.RuntimeStatus{State: "running", AppliedGeneration: 1},
				}
			case "session/get", "session/close":
				if peer.failReadback && req.Method == "session/get" {
					peer.failReadback = false
					failure = "deadline_exceeded"
					break
				}
				failure = "not_found"
				for key, observed := range peer.sessions {
					if (ref.SessionID == "" || ref.SessionID != observed.Status.NativeID) && (ref.Name != observed.Metadata.Name || ref.Namespace != observed.Metadata.Namespace) {
						continue
					}
					failure = ""
					if recovery := peer.offlineCreate; recovery != nil && ref.Name != "" && observed.Status.Reason == resource.SessionReasonOwnerReleased {
						recovery.readback = ref
					}
					if req.Method == "session/close" {
						peer.closes++
						if peer.beforeClose != nil {
							beforeClose := peer.beforeClose
							peer.mu.Unlock()
							beforeClose()
							peer.mu.Lock()
						}
						if req.Params.Precondition == nil || req.Params.Precondition.ResourceVersion != observed.Metadata.ResourceVersion {
							failure = "conflict"
							break
						}
						if peer.onClose != nil {
							peer.onClose()
						}
						observed.Metadata.ResourceVersion = "released"
						observed.Status.State, observed.Status.Reason = "offline", resource.SessionReasonOwnerReleased
						peer.sessions[key] = observed
						if peer.loseClose {
							peer.loseClose = false
							peer.mu.Unlock()
							return
						}
					}
					result = rpcwire.NewSessionV7(observed)
					break
				}
			case "session/setConfig":
				peer.configCalls++
				change := req.Params.Change
				receipt = &rpcwire.ConfigReceipt{Change: change, Evidence: rpcwire.NewDispatchEvidence(runtime.Acceptance{}), Persistence: runtime.ConfigPersistenceNotAttempted}
				switch peer.configFault {
				case "unsupported":
					failure = peer.configFault
					receipt.Evidence.Sent = rpcwire.EvidenceNo
				case "native_rejected":
					failure = peer.configFault
					receipt.Evidence = rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceNo}
				case "timeout":
					failure = "outcome_unknown"
					receipt.Evidence.Sent, receipt.Persistence = rpcwire.EvidenceYes, runtime.ConfigPersistenceUnknown
				default:
					failure = "not_found"
					for key, observed := range peer.sessions {
						if key != ref.Namespace+"/"+ref.Name {
							continue
						}
						config := *observed.Spec.Config
						if change.ID == agent.ConfigModel {
							config.Model = change.Value
						} else {
							config.Effort = change.Value
						}
						observed.Spec.Config = &config
						observed.Metadata.ResourceVersion = "config-" + strconv.Itoa(peer.configCalls)
						receipt.Evidence = rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}
						receipt.Persistence = runtime.ConfigPersistenceCommitted
						result = rpcwire.ConfigUpdatedV7{Session: rpcwire.NewSessionV7(observed), Receipt: *receipt}
						if peer.afterConfig != nil {
							observed = peer.afterConfig(observed)
						}
						peer.sessions[key] = observed
						failure = ""
						break
					}
				}
			case "session/create":
				if peer.beforeCreate != nil {
					beforeCreate := peer.beforeCreate
					peer.beforeCreate = nil
					peer.mu.Unlock()
					beforeCreate()
					peer.mu.Lock()
				}
				peer.creates++
				if len(req.Params.Content) != 0 {
					peer.inputs++
				}
				observed := resource.Session{Metadata: req.Params.Metadata, Spec: resource.SessionSpec{
					SessionSpec: req.Params.Spec.SessionSpec, RuntimeRef: req.Params.Spec.RuntimeRef.Name,
				}}
				key := observed.Metadata.Namespace + "/" + observed.Metadata.Name
				if _, occupied := peer.sessions[key]; occupied {
					failure = "conflict"
					break
				}
				sequence := strconv.Itoa(peer.creates)
				observed.Metadata.UID, observed.Metadata.ResourceVersion, observed.Metadata.Generation = "uid-"+sequence, "1", 1
				observed.Status = resource.SessionStatus{SessionID: "internal-" + sequence, NativeID: "session-" + sequence, State: "idle", AppliedGeneration: 1, RuntimeGeneration: 1}
				if observed.Spec.MCPServers != nil && len(*observed.Spec.MCPServers) == 0 {
					observed.Spec.MCPServers = nil
				}
				if peer.offlineCreate != nil {
					// massd settled an abandoned Create without a success receipt.
					observed.Status.State, observed.Status.Reason = "offline", resource.SessionReasonOwnerReleased
					failure, reason = "outcome_unknown", "create_outcome_unconfirmed"
				}
				peer.sessions[key] = observed
				if peer.loseCreate {
					peer.loseCreate, peer.failReadback = false, true
					peer.mu.Unlock()
					return
				}
				result = rpcwire.NewSessionV7(observed)
			case "session/resume":
				recovery := peer.offlineCreate
				if recovery == nil {
					failure = "unsupported"
					break
				}
				recovery.resumes = append(recovery.resumes, ref)
				if len(recovery.resumes) == 1 {
					failure, reason = "conflict", runtime.ResumeReasonCapacity
					break
				}
				recovery.retryAt = time.Now()
				if onRetry := recovery.onRetry; onRetry != nil {
					recovery.onRetry = nil
					peer.mu.Unlock()
					onRetry()
					peer.mu.Lock()
				}
				key := recovery.readback.Namespace + "/" + recovery.readback.Name
				observed := peer.sessions[key]
				if key != ref.Namespace+"/"+ref.Name {
					failure = "not_found"
					break
				}
				observed.Status.State, observed.Status.Reason = "idle", ""
				peer.sessions[key] = observed
				result = rpcwire.NewSessionV7(observed)
			case "session/prompt":
				peer.inputs++
				if peer.acceptPrompts {
					peer.promptTargets = append(peer.promptTargets, ref)
					peer.prompts = append(peer.prompts, runtime.Input{Content: req.Params.Content})
					result = rpcwire.PromptReceipt{
						Submission: "test", PromptID: req.Params.PromptID,
						Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes},
					}
				}
			case "session/inject":
				peer.inputs++
			default:
				failure = "unsupported"
			}
			peer.mu.Unlock()
			response := map[string]any{"jsonrpc": rpcwire.EnvelopeVersion, "id": req.ID, "result": result}
			if failure != "" {
				delete(response, "result")
				data := map[string]any{"code": failure, "message": failure}
				if reason != "" {
					data["reason"] = reason
				}
				if receipt != nil {
					data["receipt"] = receipt
				}
				response["error"] = map[string]any{"code": rpcwire.CodeServiceError, "message": failure, "data": data}
			}
			if conn.WriteJSON(response) != nil {
				return
			}
		}
	}))
	t.Cleanup(endpoint.Close)
	cfg.Massd = &MassdConfig{Endpoint: "ws" + strings.TrimPrefix(endpoint.URL, "http") + rpcwire.WebSocketPath}
	return peer
}

func openCreationRecoveryStore(t *testing.T, cfg Config) (*Server, sessionpkg.SessionBinding) {
	t.Helper()
	store, err := OpenStore(t.Context(), cfg, TelemetryOptions{})
	require.NoError(t, err)
	var id string
	require.NoError(t, store.database().QueryRowContext(t.Context(), "SELECT id FROM session_bindings WHERE role='router' AND retired_at IS NULL").Scan(&id))
	router, _, err := store.bindingCredentials(t.Context(), id)
	require.NoError(t, err)
	return &Server{config: cfg, store: store}, router
}

func TestBindingRecoveryRestartBeforeCreate(t *testing.T) {
	for _, drift := range []bool{false, true} {
		t.Run("policy-drift="+strconv.FormatBool(drift), func(t *testing.T) {
			ctx := t.Context()
			cfg := testStoreConfig(t)
			peer := newBindingCreationPeer(t, &cfg)
			server, binding := openCreationRecoveryStore(t, cfg)
			spec, err := makeSpec(cfg, binding)
			require.NoError(t, err)
			binding.CreationDigest, binding.IdentityDigest = sessionpkg.SpecDigest(spec, false), sessionpkg.SpecDigest(spec, true)
			require.NoError(t, server.store.reserveSessionCreation(ctx, binding))
			_, err = server.store.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_remove(body,'$.creationDigest') WHERE id=?`, binding.ID)
			require.Error(t, err)
			require.NoFileExists(t, cfg.credentialPath(binding))
			require.NoError(t, server.store.Close())

			cfg.Features.CodeModeCoreTools = drift
			server, binding = openCreationRecoveryStore(t, cfg)
			t.Cleanup(func() { require.NoError(t, server.store.Close()) })
			require.True(t, binding.PreparationStarted)
			require.Equal(t, []eventCandidate{{id: binding.ID, role: "router", seq: 1}}, server.store.eventCandidates(ctx, 0, 10, 0, allEventSequences))
			server.coordinateBinding(ctx, bindingAttempt{id: binding.ID}, allEventSequences)
			current, _, err := server.store.bindingCredentials(ctx, binding.ID)
			require.NoError(t, err)
			peer.mu.Lock()
			defer peer.mu.Unlock()
			if drift {
				require.Equal(t, "blocked", current.State)
				require.Equal(t, "session_configuration_conflict", current.LastError)
				require.Empty(t, current.SessionUID)
				require.Zero(t, peer.creates)
				require.NoFileExists(t, cfg.credentialPath(binding))
				return
			}
			require.Equal(t, "ready", current.State)
			require.Equal(t, current.Namespace+"/"+current.Name, current.SessionUID)
			require.Equal(t, 1, peer.creates)
			require.Zero(t, peer.inputs)
		})
	}
}

func TestBindingRecoveryRestartLostCreateAndCodeMode(t *testing.T) {
	ctx := t.Context()
	cfg := testStoreConfig(t)
	peer := newBindingCreationPeer(t, &cfg)
	peer.loseCreate = true
	server, original := openCreationRecoveryStore(t, cfg)
	server.coordinateBinding(ctx, bindingAttempt{id: original.ID}, allEventSequences)
	pending, oldToken, err := server.store.bindingCredentials(ctx, original.ID)
	require.NoError(t, err)
	require.Equal(t, "pending", pending.State)
	require.Empty(t, pending.SessionUID)
	require.True(t, pending.PreparationStarted)
	require.NoError(t, server.store.Close())

	cfg.Features.CodeModeCoreTools = true
	server, binding := openCreationRecoveryStore(t, cfg)
	t.Cleanup(func() { require.NoError(t, server.store.Close()) })
	rescan := func() sessionpkg.SessionBinding {
		t.Helper()
		_, err := server.store.database().ExecContext(ctx, "UPDATE session_bindings SET next_attempt_at='',body=json_remove(body,'$.nextAttemptAt') WHERE id=?", binding.ID)
		require.NoError(t, err)
		require.NotEmpty(t, server.store.eventCandidates(ctx, 0, 10, 0, allEventSequences))
		server.coordinateBinding(ctx, bindingAttempt{id: binding.ID}, allEventSequences)
		current, _, err := server.store.bindingCredentials(ctx, binding.ID)
		require.NoError(t, err)
		return current
	}
	firstRead := rescan()
	require.Equal(t, "pending", firstRead.State)
	require.Equal(t, "session_prepare_read_deadline_exceeded", firstRead.LastError)
	require.Empty(t, firstRead.SessionUID)
	rescan()
	blocked, token, err := server.store.bindingCredentials(ctx, binding.ID)
	require.NoError(t, err)
	require.Equal(t, "blocked", blocked.State)
	require.Equal(t, codeModeConfigurationChanged, blocked.LastError)
	require.Equal(t, blocked.Namespace+"/"+blocked.Name, blocked.SessionUID)
	require.Equal(t, "session-1", blocked.SessionID)
	require.Equal(t, oldToken, token)

	request := sessionpkg.RecoveryRequest{SessionBindingID: binding.ID, OperationID: "replace", Mode: "replace", Reconciliation: "reviewed old Session", AcceptPossibleDuplicate: true}
	recoverBinding := func(ctx context.Context) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/recoveries", nil)
		w := httptest.NewRecorder()
		server.applyInputRecovery(w, r, request)
		return w
	}
	key := binding.Namespace + "/" + binding.Name
	peer.mu.Lock()
	old := peer.sessions[key]
	old.Status.State = "unknown"
	peer.sessions[key] = old
	peer.mu.Unlock()
	require.Equal(t, http.StatusConflict, recoverBinding(ctx).Code)
	stillCurrent, _, err := server.store.bindingCredentials(ctx, binding.ID)
	require.NoError(t, err)
	require.Empty(t, stillCurrent.RetiredAt)

	canceledRequest, cancel := context.WithCancel(ctx)
	defer cancel()
	peer.mu.Lock()
	require.Zero(t, peer.closes)
	require.Equal(t, 1, peer.creates)
	old.Status.State = "idle"
	peer.sessions[key], peer.onClose = old, cancel
	peer.loseClose = true
	peer.mu.Unlock()
	require.Equal(t, http.StatusConflict, recoverBinding(canceledRequest).Code)
	require.ErrorIs(t, canceledRequest.Err(), context.Canceled)
	beforeReplacement, _, err := server.store.bindingCredentials(ctx, binding.ID)
	require.NoError(t, err)
	require.Empty(t, beforeReplacement.RetiredAt)
	require.NoError(t, server.store.Close())
	server, _ = openCreationRecoveryStore(t, cfg)
	updated := recoverBinding(ctx)
	require.Equal(t, http.StatusOK, updated.Code, updated.Body.String())
	require.Equal(t, updated.Body.String(), recoverBinding(ctx).Body.String())
	var operation sessionpkg.Recovery
	require.NoError(t, json.Unmarshal(updated.Body.Bytes(), &operation))
	require.Equal(t, binding.Generation+1, operation.ReplacementGeneration)
	next, nextToken, err := server.store.bindingCredentials(ctx, operation.ReplacementSessionBindingID)
	require.NoError(t, err)
	require.NotEqual(t, oldToken, nextToken)
	server.coordinateBinding(ctx, bindingAttempt{id: next.ID}, allEventSequences)
	active, _, err := server.store.bindingCredentials(ctx, next.ID)
	require.NoError(t, err)
	require.Equal(t, "ready", active.State)
	require.Equal(t, active.Namespace+"/"+active.Name, active.SessionUID)
	tx, err := server.store.beginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	require.Equal(t, "stale_binding", errorCode(checkBinding(ctx, tx, blocked)))
	require.NoError(t, checkBinding(ctx, tx, active))
	var hasSpecColumn, hasSpecBody, hasSpecOperations, hasSpecEvents bool
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM pragma_table_info('session_bindings') WHERE name='spec'),
 EXISTS(SELECT 1 FROM session_bindings, json_tree(body) WHERE key='spec' OR key='systemPrompt' OR key='mcpServers'),
 EXISTS(SELECT 1 FROM session_bindings, json_tree(recovery_operations) WHERE key='spec' OR key='systemPrompt' OR key='mcpServers'),
 EXISTS(SELECT 1 FROM internal_events WHERE coalesce(internal_info,'') LIKE '%systemPrompt%' OR coalesce(internal_info,'') LIKE '%mcpServers%')`).
		Scan(&hasSpecColumn, &hasSpecBody, &hasSpecOperations, &hasSpecEvents))
	require.False(t, hasSpecColumn || hasSpecBody || hasSpecOperations || hasSpecEvents)
	peer.mu.Lock()
	defer peer.mu.Unlock()
	require.Equal(t, 2, peer.creates)
	require.Equal(t, 1, peer.closes)
	require.Zero(t, peer.inputs)
	require.Equal(t, resource.SessionReasonOwnerReleased, peer.sessions[key].Status.Reason)
}

func TestBindingIdentityAndLateCreateRejectsExistingName(t *testing.T) {
	ctx := t.Context()
	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = true
	peer := newBindingCreationPeer(t, &cfg)
	original, first := openCreationRecoveryStore(t, cfg)
	original.coordinateBinding(ctx, bindingAttempt{id: first.ID}, allEventSequences)
	active, _, err := original.store.bindingCredentials(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, "ready", active.State)
	require.NoError(t, original.store.Close())

	cfg.DataDir = t.TempDir()
	server, fresh := openCreationRecoveryStore(t, cfg)
	t.Cleanup(func() { require.NoError(t, server.store.Close()) })
	require.Equal(t, first.Name, fresh.Name)
	require.Equal(t, first.Namespace, fresh.Namespace)
	spec, err := makeSpec(cfg, fresh)
	require.NoError(t, err)
	peer.mu.Lock()
	require.Equal(t, active.CreationDigest, sessionpkg.SpecDigest(spec, false))
	peer.mu.Unlock()
	server.coordinateBinding(ctx, bindingAttempt{id: fresh.ID}, allEventSequences)
	blocked, _, err := server.store.bindingCredentials(ctx, fresh.ID)
	require.NoError(t, err)
	require.Equal(t, "blocked", blocked.State)
	require.Equal(t, "session_configuration_conflict", blocked.LastError)
	require.False(t, blocked.PreparationStarted)
	require.Empty(t, blocked.SessionUID)
	require.NoFileExists(t, cfg.credentialPath(fresh))
	peer.mu.Lock()
	defer peer.mu.Unlock()
	require.Equal(t, 1, peer.creates)
	require.Zero(t, peer.closes)
}
