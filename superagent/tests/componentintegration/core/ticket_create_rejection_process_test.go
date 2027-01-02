package core_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

const recoveringTicketRuntime = "recovering"

func ticketCreateFixture(t *testing.T, endpoint string) *corefixture.Fixture {
	t.Helper()
	fixture := corefixture.New(t)
	fixture.ConfigureExecution(endpoint)
	config, err := os.ReadFile(fixture.Config)
	require.NoError(t, err)
	configured := strings.Replace(string(config), "name: default\n        runtimeRef: agent", "name: default\n        runtimeRef: "+recoveringTicketRuntime, 1)
	require.NotEqual(t, string(config), configured)
	corefixture.WriteFile(t, fixture.Config, configured)
	return fixture
}

func TestTicketCreateRejectionRecovery(t *testing.T) {
	for _, scenario := range []string{"cancel-reopen", "direct-runtime-recovery", "replace-before-dispatch"} {
		t.Run(scenario, func(t *testing.T) {
			const runtimeName = recoveringTicketRuntime
			boundary := corefixture.NewRouteBoundaryWithRuntime(t, "codex", runtimeName, "agent")
			ctx := t.Context()
			target, err := boundary.Svc.GetRuntime(runtimeName)
			require.NoError(t, err)
			require.NoError(t, boundary.Svc.DeleteRuntime(runtimeName))
			fixture := ticketCreateFixture(t, boundary.URL)
			operator := strings.Repeat("b", 48)
			fixture.SeedToken("admin.token", operator)
			process := fixture.Start()
			owner, _ := workBoundaryIssue(t, fixture, process)
			issue := startRoleMCP(t, fixture, owner)
			created := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(fixture.Dir, "draft"))
			original := corefixture.WaitBinding(t, process, "ticket", created.Ticket.CurrentSessionBindingID, "unassigned")
			path := "session-bindings/" + original.ID
			targetRef := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
			require.Equal(t, runtimeName, original.RuntimeRef)
			currentTicket := created.Ticket
			expected := original
			if scenario == "replace-before-dispatch" {
				request := map[string]any{"operationId": "correct-target", "expectedConfigRevision": original.ConfigRevision, "runtimeRef": "agent"}
				replace := func() []byte {
					t.Helper()
					status, reply := corefixture.Request(t, http.MethodPost, process.Endpoint, "/apis/core/v1/"+path+"/replacements", operator, request)
					require.Equal(t, http.StatusOK, status, "%s", reply)
					return reply
				}
				first := replace()
				require.JSONEq(t, string(first), string(replace()))
				var receipt struct {
					OperationID          string `json:"operationId"`
					BindingID            string `json:"bindingId"`
					ReplacementBindingID string `json:"replacementBindingId"`
					Status               string `json:"status"`
				}
				require.NoError(t, json.Unmarshal(first, &receipt))
				require.Equal(t, "correct-target", receipt.OperationID)
				require.Equal(t, original.ID, receipt.BindingID)
				require.Equal(t, "completed", receipt.Status)
				currentTicket = corefixture.ReadRecord[ticketpkg.Ticket](t, process, "tickets/"+created.Ticket.ID)
				require.NotEqual(t, original.ID, currentTicket.CurrentSessionBindingID)
				require.Equal(t, currentTicket.CurrentSessionBindingID, receipt.ReplacementBindingID)
				expected = corefixture.WaitBinding(t, process, "ticket", currentTicket.CurrentSessionBindingID, "unassigned")
				require.Equal(t, 1, expected.Generation-original.Generation)
				require.Equal(t, "agent", expected.RuntimeRef)
			}
			send := corefixture.TicketLifecycle("dispatch-a", currentTicket)
			dispatch := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", send)
			require.Equal(t, dispatch, mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", send))
			eventA := dispatch.NotificationEventID
			var reopen ticketpkg.TicketRequest
			if scenario != "replace-before-dispatch" {
				require.EventuallyWithT(t, func(collect *assert.CollectT) {
					pending := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, path)
					assert.Equal(collect, "pending", pending.State)
					assert.Contains(collect, pending.LastError, "session_prepare_not_found:")
					assert.Empty(collect, pending.SessionID)
				}, 7*time.Second, 25*time.Millisecond)
				_, err := boundary.Svc.GetSession(targetRef)
				require.ErrorIs(t, err, store.ErrNotFound)
				if scenario == "cancel-reopen" {
					process.Stop(t, false)
					process = fixture.Start()
					issue = startRoleMCP(t, fixture, corefixture.WaitBinding(t, process, "issue", owner.OwnerID, "ready"))
					cancel := corefixture.TicketLifecycle("cancel-a", dispatch.Ticket)
					canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", cancel)
					require.Equal(t, "canceled", canceled.Ticket.Status)
					require.Equal(t, canceled, mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", cancel))
					removed := corefixture.WaitWorkEvent(t, process, eventA, "superseded")
					require.Empty(t, removed.SentAt)
					require.Eventually(t, func() bool {
						binding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, path)
						return binding.Stop != nil && (binding.Stop.Status == "blocked" || binding.Stop.Status == "observed")
					}, 7*time.Second, 25*time.Millisecond)
					reopen = corefixture.TicketLifecycle("dispatch-b", canceled.Ticket)
					dispatch = mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", reopen)
					require.Equal(t, "active", dispatch.Ticket.Status)
					require.NotEqual(t, eventA, dispatch.NotificationEventID)
					require.Equal(t, dispatch, mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", reopen))
				}
				_, err = boundary.Svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: runtimeName}, Spec: target.Spec})
				require.NoError(t, err)
				running, err := boundary.Svc.StartRuntime(ctx, runtimeName)
				require.NoError(t, err)
				require.Equal(t, "running", running.Status.State)
			}
			require.NotNil(t, dispatch.SessionBinding)
			require.Equal(t, expected.ID, dispatch.SessionBinding.ID)
			if scenario == "cancel-reopen" {
				reconciled := func() sessionpkg.SessionBinding {
					t.Helper()
					var binding sessionpkg.SessionBinding
					require.Eventually(t, func() bool {
						binding = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, path)
						return binding.State == "ready" || strings.Contains(binding.LastError, "session_writer_unconfirmed")
					}, 7*time.Second, 25*time.Millisecond)
					return binding
				}
				beforeRestart := reconciled()
				t.Logf("before reopening SQLite: state=%s lastError=%s handoffPending=%v sessionUid=%q", beforeRestart.State, beforeRestart.LastError, beforeRestart.HandoffPending, beforeRestart.SessionUID)
				if beforeRestart.State == "ready" {
					corefixture.WaitWorkEvent(t, process, dispatch.NotificationEventID, "sent")
				}
				process.Stop(t, false)
				process = fixture.Start()
				current := reconciled()
				t.Logf("after reopening SQLite: state=%s lastError=%s handoffPending=%v sessionUid=%q", current.State, current.LastError, current.HandoffPending, current.SessionUID)
				require.Equal(t, "ready", current.State, "%+v", current.LastError)
				require.Equal(t, beforeRestart.Namespace+"/"+beforeRestart.Name, current.Namespace+"/"+current.Name)
				resumedIssue := startRoleMCP(t, fixture, corefixture.WaitBinding(t, process, "issue", owner.OwnerID, "ready"))
				require.Equal(t, dispatch, mcpWork[ticketpkg.WorkReceipt](t, resumedIssue, "reopen_ticket", reopen))
				corefixture.WaitWorkEvent(t, process, eventA, "superseded")
			}
			ready := corefixture.WaitBinding(t, process, "ticket", expected.ID, "ready")
			require.Equal(t, expected.Name, ready.Name)
			require.Equal(t, expected.Namespace, ready.Namespace)
			require.Equal(t, expected.Generation, ready.Generation)
			require.Equal(t, expected.RuntimeRef, ready.RuntimeRef)
			require.Equal(t, dispatch.NotificationEventID, ready.StartEventID)
			require.False(t, ready.HandoffPending)
			native, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: ready.Namespace, Name: ready.Name})
			require.NoError(t, err)
			require.NotEmpty(t, ready.SessionID)
			require.Equal(t, native.Metadata.Namespace+"/"+native.Metadata.Name, ready.Namespace+"/"+ready.Name)
			require.Subset(t, native.Metadata.Annotations, sessionpkg.BindingAnnotations(ready))
			require.Equal(t, native.Status.NativeID, ready.SessionID)
			require.Equal(t, ready.RuntimeRef, native.Spec.RuntimeRef)
			corefixture.WaitWorkEvent(t, process, dispatch.NotificationEventID, "sent")
			if scenario != "replace-before-dispatch" {
				boundary.Driver.Mu.Lock()
				defer boundary.Driver.Mu.Unlock()
				require.Equal(t, 1, boundary.Driver.Opens)
				inputs := boundary.Driver.Inputs[boundary.NativeID(t, ready.SessionID)]
				require.Len(t, inputs, 1)
				require.Contains(t, inputs[0].Content[0].Text.Text, dispatch.NotificationEventID)
				if scenario == "cancel-reopen" {
					require.NotContains(t, inputs[0].Content[0].Text.Text, eventA)
				}
			}
		})
	}
}

type ticketCreateResponseGate struct {
	transport.API
	scenario string
	attempts atomic.Int32
	created  chan resource.Session
	release  chan struct{}
}

func (gate *ticketCreateResponseGate) CreateSession(ctx context.Context, request resource.Session) (resource.Session, error) {
	if request.Spec.RuntimeRef != recoveringTicketRuntime {
		return gate.API.CreateSession(ctx, request)
	}
	attempt := gate.attempts.Add(1)
	if gate.scenario == "unknown-then-rejected" && attempt == 1 || gate.scenario == "rejected-then-unknown" && attempt > 1 {
		return resource.Session{}, &runtime.OperationError{Code: "outcome_unknown", Reason: "create_outcome_unconfirmed"}
	}
	found, err := gate.API.CreateSession(ctx, request)
	if err == nil && gate.scenario == "late-receipt" && attempt == 1 {
		gate.created <- found
		select {
		case <-gate.release:
		case <-ctx.Done():
			return resource.Session{}, ctx.Err()
		}
	}
	return found, err
}

func TestTicketCreateHandoffPreservesUnconfirmedWriter(t *testing.T) {
	for _, scenario := range []string{"unknown-then-rejected", "rejected-then-unknown", "late-receipt"} {
		t.Run(scenario, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundaryWithRuntime(t, "codex", recoveringTicketRuntime, "agent")
			target, err := boundary.Svc.GetRuntime(recoveringTicketRuntime)
			require.NoError(t, err)
			if scenario != "late-receipt" {
				require.NoError(t, boundary.Svc.DeleteRuntime(recoveringTicketRuntime))
			}
			gate := &ticketCreateResponseGate{
				API: boundary.Svc, scenario: scenario, created: make(chan resource.Session, 1), release: make(chan struct{}),
			}
			release := sync.OnceFunc(func() { close(gate.release) })
			defer release()
			rpc, err := transport.New(gate, transport.Options{WriteTimeout: time.Second, ServerVersion: "ticket-create-response"})
			require.NoError(t, err)
			httpServer := httptest.NewServer(rpc)
			t.Cleanup(func() { rpc.Shutdown(); httpServer.Close() })
			fixture := ticketCreateFixture(t, "ws"+strings.TrimPrefix(httpServer.URL, "http")+"/jsonrpc")
			process := fixture.Start()
			owner, _ := workBoundaryIssue(t, fixture, process)
			issue := startRoleMCP(t, fixture, owner)
			draft := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(fixture.Dir, "draft"))
			workA := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", corefixture.TicketLifecycle("dispatch-a", draft.Ticket))
			path := "session-bindings/" + draft.Ticket.CurrentSessionBindingID
			var old resource.Session
			var originalRef resource.SessionRef
			if scenario == "late-receipt" {
				select {
				case old = <-gate.created:
				case <-time.After(7 * time.Second):
					t.Fatal("missing held creation receipt")
				}
				originalRef = resource.SessionRef{Namespace: old.Metadata.Namespace, Name: old.Metadata.Name}
				observeFixtureState(t, boundary, sessionpkg.SessionBinding{
					SessionID: old.Status.NativeID, Namespace: old.Metadata.Namespace, Name: old.Metadata.Name,
				}, "running")
				pending := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, path)
				require.Empty(t, pending.SessionID)
			} else {
				pending := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, path)
				originalRef = resource.SessionRef{Namespace: pending.Namespace, Name: pending.Name}
				latestError := "session_prepare_outcome_unknown:create_outcome_unconfirmed"
				if scenario == "unknown-then-rejected" {
					latestError = "session_prepare_not_found:"
				}
				require.EventuallyWithT(t, func(collect *assert.CollectT) {
					pending := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, path)
					assert.GreaterOrEqual(collect, gate.attempts.Load(), int32(2))
					assert.Contains(collect, pending.LastError, latestError)
					assert.Empty(collect, pending.SessionID)
				}, 7*time.Second, 25*time.Millisecond)
			}
			require.NotEmpty(t, originalRef.Namespace)
			require.NotEmpty(t, originalRef.Name)
			canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel-a", workA.Ticket))
			workB := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", corefixture.TicketLifecycle("dispatch-b", canceled.Ticket))
			require.Equal(t, "active", workB.Ticket.Status)
			require.Equal(t, draft.Ticket.CurrentSessionBindingID, workB.Ticket.CurrentSessionBindingID)
			attempts := gate.attempts.Load()
			release()
			if scenario != "late-receipt" {
				_, err := boundary.Svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: recoveringTicketRuntime}, Spec: target.Spec})
				require.NoError(t, err)
				_, err = boundary.Svc.StartRuntime(t.Context(), recoveringTicketRuntime)
				require.NoError(t, err)
			}
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				blocked := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, path)
				assert.Equal(collect, "pending", blocked.State)
				assert.True(collect, blocked.HandoffPending)
				assert.Contains(collect, blocked.LastError, "session_writer_unconfirmed")
				assert.Equal(collect, originalRef.Namespace, blocked.Namespace)
				assert.Equal(collect, originalRef.Name, blocked.Name)
				assert.Equal(collect, workB.NotificationEventID, blocked.StartEventID)
			}, 7*time.Second, 25*time.Millisecond)
			require.Equal(t, attempts, gate.attempts.Load(), "handoff must not start another Create")
			require.Empty(t, corefixture.WaitWorkEvent(t, process, workA.NotificationEventID, "superseded").SentAt)
			require.Empty(t, corefixture.WaitWorkEvent(t, process, workB.NotificationEventID, "pending").SentAt)
			boundary.Driver.Mu.Lock()
			defer boundary.Driver.Mu.Unlock()
			require.Empty(t, boundary.Driver.Inputs)
			if scenario == "late-receipt" {
				require.Equal(t, 1, boundary.Driver.Opens)
			} else {
				require.Zero(t, boundary.Driver.Opens)
			}
		})
	}
}
