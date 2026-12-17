package core_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func inspectRoleBinding(t *testing.T, p *corefixture.Process, operatorFile, id string) core.SessionBindingInspection {
	t.Helper()
	cmd := corefixture.Command(t.Context(), corefixture.BuildCoreWithGates(t), "inspect-session-binding", id, "--endpoint", p.Endpoint, "--operator-token-file", operatorFile)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	var inspection core.SessionBindingInspection
	require.NoError(t, json.Unmarshal(out, &inspection))
	return inspection
}

func TestTicketSessionRecoveryThroughMassd(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
	endpoint, massd, factory := startRecoveryMASS(t, t.TempDir(), "", &spec)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	issueBinding, source := nativeWorkIssue(t, f, p, peer, router, "ticket-recovery")
	issue := startRoleMCP(t, f, issueBinding)
	create := corefixture.TicketInput(f.Dir, "recoverable-ticket")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	create.Refs = corefixture.MessageRefs(source.MessageID)
	work := mcpWork[core.WorkReceipt](t, issue, "create_ticket", create)
	old := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	ticketMCP := startRoleMCP(t, f, old)
	first := peer.next(t, "turn/start")
	assertPublicRefs(t, decodeInternalBatch(t, first, work.SessionBinding.StartEventID)[0], create.Refs)
	require.NotContains(t, first.text, "Original input ticket-recovery")
	first.accept()
	sent := corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	history := mcpWork[core.ReplyReceipt](t, ticketMCP, "reply_issue", core.ReplyIssueRequest{OperationID: "retain-progress", Content: corefixture.MarkdownReply("Original output")})
	report := peer.next(t, "turn/start")
	decodeInternalBatch(t, report, history.EventID)
	report.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitWorkEvent(t, p, history.EventID, "sent")
	ticket := mcpWork[core.WorkReceipt](t, ticketMCP, "get_ticket", struct{}{}).Ticket
	ref := resource.SessionRef{SessionID: old.SessionID}
	var original resource.Session
	require.NoError(t, massd.GetSession(t.Context(), ref, &original))
	var closed resource.Session
	require.NoError(t, massd.CloseSession(t.Context(), ref, &closed))
	require.Equal(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
	gate := &nativeOpenGate{entered: make(chan struct{}), release: make(chan struct{})}
	peer.resumeGates.Store(old.SessionID, gate)
	continued := mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", core.TicketRequest{
		OperationID: "resume-ticket", TicketID: ticket.ID, ExpectedRevision: ticket.Revision,
		Content: corefixture.WorkContent("Resume the same Ticket Session using the saved workspace."),
	})
	select {
	case <-gate.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("Core did not resume the original Session")
	}
	var opening resource.Session
	require.NoError(t, massd.GetSession(t.Context(), ref, &opening))
	require.Equal(t, "opening", string(opening.Status.State))
	unrelated := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("unrelated-during-resume"))
	routerInput := peer.next(t, "turn/start")
	require.Equal(t, routerBinding.SessionID, routerInput.session)
	decodeInternalBatch(t, routerInput, unrelated.EventID)
	routerInput.accept()
	corefixture.WaitRouteStatus(t, p, unrelated.EventID, "sent")
	require.Eventually(t, func() bool {
		binding := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+old.ID)
		return binding.State == "pending" && strings.HasPrefix(binding.LastError, "session_prepare_")
	}, 10*time.Second, 25*time.Millisecond, "Core should record its resume timeout before the late response")
	require.Len(t, ticketBindings(t, p), 1)
	close(gate.release)
	update := peer.next(t, "turn/start")
	require.Equal(t, original.Status.SessionID, update.session)
	decodeInternalBatch(t, update, continued.NotificationEventID)
	update.answer <- nativeSubmitAnswer{workID: "continued"}

	corefixture.WaitWorkEvent(t, p, continued.NotificationEventID, "sent")
	resumed := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	require.Equal(t, old.SessionID, resumed.SessionID)
	require.Equal(t, old.SessionUID, resumed.SessionUID)
	var applied resource.Session
	require.NoError(t, massd.GetSession(t.Context(), ref, &applied))
	require.Equal(t, original.Spec, applied.Spec)
	require.Equal(t, sent, corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent"))

	reply := mcpWork[core.ReplyReceipt](t, ticketMCP, "reply_issue", core.ReplyIssueRequest{OperationID: "continued", Content: corefixture.MarkdownReply("done")})
	deliverReminderTestReply(t, p, peer, issueBinding)
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
	update.end("continued")
	waitTicketObservation(t, p, &old, "ended")
	require.NoError(t, massd.CloseSession(t.Context(), ref, &closed))
	factory.missing.Store(&old)
	request := corefixture.StartRequest("lost", continued.Ticket)
	request.Refs = corefixture.MessageRefs(source.MessageID)
	request.Refs[0].Inline = true
	lost := mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", request)
	started := peer.next(t, "turn/start")
	assertPublicRefs(t, decodeInternalBatch(t, started, lost.NotificationEventID)[0], create.Refs)
	require.Contains(t, started.text, `"inlineRefs":[1]`)
	require.Equal(t, 1, strings.Count(started.text, "Original input ticket-recovery"))
	retired := corefixture.WaitBinding(t, p, "ticket", old.ID, "revoked")
	require.NotNil(t, retired.Recovery)
	next := retired.Recovery.ReplacementSessionBindingID
	successor := corefixture.WaitBinding(t, p, "ticket", next, "ready")
	require.Equal(t, old.Generation+1, successor.Generation)
	require.Equal(t, successor.Generation, retired.Recovery.ReplacementGeneration)
	require.Equal(t, successor.Name, retired.Recovery.ReplacementName)
	require.Equal(t, lost.NotificationEventID, successor.StartEventID)
	require.Equal(t, started.session, successor.SessionID)
	require.NotEqual(t, old.SessionID, successor.SessionID)
	require.NotEqual(t, old.SessionUID, successor.SessionUID)
	require.Equal(t, old.Workspace, successor.Workspace)
	assertSessionProfile(t, massd, peer, successor, corefixture.TicketModel)
	started.accept()
	corefixture.WaitWorkEvent(t, p, lost.NotificationEventID, "sent")
	current := startRoleMCP(t, f, successor)
	continuation := mcpWork[core.WorkReceipt](t, current, "get_ticket", struct{}{})
	require.Equal(t, next, continuation.Ticket.CurrentSessionBindingID)
	require.Equal(t, ticket.ID, continuation.Ticket.ID)
	mcpWork[map[string]any](t, current, "get_trigger_message", map[string]string{"messageId": source.MessageID})
	mcpWork[map[string]any](t, issue, "get_internal_event", map[string]string{"event_id": history.EventID})
	require.Equal(t, "revoked", corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+work.SessionBinding.ID).State)
	mcpWorkError(t, ticketMCP, "get_ticket", "stale_binding", struct{}{})
	require.Len(t, ticketBindings(t, p), 2)
	require.EqualValues(t, 4, peer.threadIDs.Load())
	require.NoError(t, massd.GetSession(t.Context(), ref, &closed))
	require.Equal(t, resource.SessionReasonRecoveryMissing, closed.Status.Reason)
	require.Equal(t, sent, corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent"))
}

func TestTicketRecoveryRestartAtReplacement(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
	endpoint, massd, factory := startRecoveryMASS(t, t.TempDir(), "", &spec)
	var stage atomic.Int32
	paused := make(chan int32, 1)
	proceed := make(chan struct{})
	defer close(proceed)
	pause := func(step int32) {
		paused <- step
		<-proceed
	}
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		if method == "session/resume" && stage.CompareAndSwap(1, 2) {
			pause(1)
			return "conflict", runtime.ResumeReasonCapacity, true
		}
		if method == "session/create" && stage.CompareAndSwap(2, 3) {
			pause(2)
			return "unavailable", "interrupted", true
		}
		return "", "", false
	}, nil)
	proxy = corefixture.DropRPCResponse(t, proxy, func(method string) bool {
		return method == "session/create" && stage.CompareAndSwap(3, 4)
	}, func() { pause(3) })
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	issue, owner := startReminderIssue(t, f, p, peer)
	work, old, first := startReminderWorker(t, f, p, peer, issue)
	prior := startRoleMCP(t, f, old)
	first.answer <- nativeSubmitAnswer{workID: "finished"}
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	submitObservationReply(t, f, p, old, "finished")
	deliverReminderTestReply(t, p, peer, owner)
	first.end("finished")
	waitTicketObservation(t, p, &old, "ended")
	var closed resource.Session
	require.NoError(t, massd.CloseSession(t.Context(), resource.SessionRef{SessionID: old.SessionID}, &closed))
	factory.missing.Store(&old)
	stage.Store(1)
	update := updateReminderWork(t, issue, work)
	var operation, candidate, name string
	for step := int32(1); step <= 3; step++ {
		select {
		case got := <-paused:
			require.Equal(t, step, got)
		case <-time.After(12 * time.Second):
			t.Fatalf("did not reach recovery step %d", step)
		}
		b := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+old.ID)
		require.NotNil(t, b.Recovery)
		if step == 1 {
			operation = b.Recovery.ID
			require.NotEmpty(t, operation)
			require.Equal(t, "pending", b.State)
			require.Len(t, ticketBindings(t, p), 1)
		} else {
			require.Equal(t, operation, b.Recovery.ID)
			require.Equal(t, "revoked", b.State)
			mcpWorkError(t, prior, "get_ticket", "stale_binding", struct{}{})
			if step == 2 {
				candidate, name = b.Recovery.ReplacementSessionBindingID, b.Recovery.ReplacementName
				require.NotEmpty(t, candidate)
				require.NotEmpty(t, name)
			}
			require.Equal(t, candidate, b.Recovery.ReplacementSessionBindingID)
			current := corefixture.WaitBinding(t, p, "ticket", candidate, "pending")
			require.Equal(t, name, current.Name)
			require.Equal(t, old.Generation+1, current.Generation)
			require.Len(t, ticketBindings(t, p), 2)
			require.EqualValues(t, step+1, peer.threadIDs.Load())
		}
		corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "pending")
		p.Stop(t, true)
		proceed <- struct{}{}
		p = f.Start()
	}
	call := peer.next(t, "turn/start")
	decodeInternalBatch(t, call, update.NotificationEventID)
	call.accept()
	corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
	p.Stop(t, true)
	p = f.Start()
	current := corefixture.WaitBinding(t, p, "ticket", candidate, "ready")
	require.Equal(t, name, current.Name)
	require.Equal(t, call.session, current.SessionID)
	require.NotEqual(t, old.SessionUID, current.SessionUID)
	require.EqualValues(t, 4, peer.threadIDs.Load())
	require.Len(t, ticketBindings(t, p), 2)
	mcpWorkError(t, prior, "get_ticket", "stale_binding", struct{}{})
	mcpWork[core.WorkReceipt](t, startRoleMCP(t, f, current), "get_ticket", struct{}{})
	require.Equal(t, owner.SessionUID, corefixture.WaitBinding(t, p, "issue", owner.OwnerID, "ready").SessionUID)
	peer.quiet(t, 250*time.Millisecond)
}

func TestTicketRecoveryCapacityBeforeCredentialRotation(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
	endpoint, massd, _ := startRecoveryMASS(t, t.TempDir(), "", &spec)
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "conflict", runtime.ResumeReasonCapacity, method == "session/resume"
	}, nil)
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	issue, owner := startReminderIssue(t, f, p, peer)
	work, old, reply := startAnsweredTicket(t, f, p, peer, issue, owner)
	done := mcpWork[core.WorkReceipt](t, issue, "complete_ticket", acceptance("accept", work.Ticket, reply.EventID))
	corefixture.WaitObservedStop(t, p, "session-bindings", old.ID)
	var original resource.Session
	ref := resource.SessionRef{SessionID: old.SessionID}
	require.NoError(t, massd.GetSession(t.Context(), ref, &original))
	reopened := mcpWork[core.WorkReceipt](t, issue, "reopen_ticket", corefixture.StartRequest("resume-with-work", done.Ticket))
	require.True(t, reopened.SessionBinding.ReusedSession)
	failed := corefixture.WaitBinding(t, p, "ticket", reopened.SessionBinding.ID, "revoked")
	require.NotNil(t, failed.Recovery)
	current := corefixture.WaitBinding(t, p, "ticket", failed.Recovery.ReplacementSessionBindingID, "ready")
	require.Equal(t, old.Generation+2, current.Generation)
	require.NotEqual(t, old.SessionID, current.SessionID)
	var observed resource.Session
	require.NoError(t, massd.GetSession(t.Context(), ref, &observed))
	require.Equal(t, original.Spec, observed.Spec)
	require.Equal(t, resource.SessionReasonOwnerReleased, observed.Status.Reason)
	call := peer.next(t, "turn/start")
	require.Equal(t, current.SessionID, call.session)
	decodeInternalBatch(t, call, reopened.NotificationEventID)
	call.accept()
	corefixture.WaitWorkEvent(t, p, reopened.NotificationEventID, "sent")
}

func TestTicketRecoveryDeadline(t *testing.T) {
	for _, scenario := range []string{"temporary", "persistent", "writer_unconfirmed", "chat_after_end", "forbidden"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
			endpoint, massd, factory := startRecoveryMASS(t, t.TempDir(), "", &spec)
			var calls atomic.Int32
			proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
				if method != "session/resume" {
					return "", "", false
				}
				attempt := calls.Add(1)
				switch scenario {
				case "temporary":
					return "conflict", runtime.ResumeReasonRuntimeUnavailable, attempt == 1
				case "persistent", "chat_after_end":
					return "conflict", runtime.ResumeReasonCapacity, true
				case "forbidden":
					return "forbidden", "access_denied", true
				default:
					return "", "", false
				}
			}, nil)
			f, _ := corefixture.EventFixture(t, proxy)
			p := f.Start()
			issue, owner := startReminderIssue(t, f, p, peer)
			work, old, first := startReminderWorker(t, f, p, peer, issue)
			first.answer <- nativeSubmitAnswer{workID: "original"}
			corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
			submitObservationReply(t, f, p, old, "progress")
			deliverReminderTestReply(t, p, peer, owner)
			if scenario != "writer_unconfirmed" {
				first.end("original")
				waitTicketObservation(t, p, &old, "ended")
			} else {
				factory.missing.Store(&old)
			}
			if scenario == "chat_after_end" {
				submitted := make(chan nativeSubmitCall, 1)
				go func() {
					select {
					case chat := <-peer.calls:
						submitted <- chat
						chat.answer <- nativeSubmitAnswer{workID: "chat"}
					case <-t.Context().Done():
					}
				}()
				status, data := corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/session-bindings/"+old.ID+"/chat", "",
					map[string]string{"action": "prompt", "text": "Continue editing"})
				require.Equal(t, http.StatusOK, status, string(data))
				select {
				case chat := <-submitted:
					require.Equal(t, "turn/start", chat.method)
					require.Equal(t, old.SessionID, chat.session)
					require.Equal(t, "Continue editing", chat.text)
				default:
					t.Fatal("chat returned before the native submission")
				}
			}
			var closed resource.Session
			require.NoError(t, massd.CloseSession(t.Context(), resource.SessionRef{SessionID: old.SessionID}, &closed))
			update := updateReminderWork(t, issue, work)
			require.Eventually(t, func() bool { return calls.Load() >= 1 }, 6*time.Second, 25*time.Millisecond)
			require.Len(t, ticketBindings(t, p), 1)
			if scenario == "writer_unconfirmed" || scenario == "chat_after_end" || scenario == "forbidden" {
				require.Eventually(t, func() bool {
					current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+old.ID)
					return current.State == "pending" && strings.Contains(current.LastError, "operator_review_required") && current.NextAttemptAt != ""
				}, 18*time.Second, 100*time.Millisecond)
				require.Greater(t, calls.Load(), int32(1))
				require.Len(t, ticketBindings(t, p), 1)
				corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "pending")
				require.EqualValues(t, 3, peer.threadIDs.Load())
				peer.quiet(t, 250*time.Millisecond)
				return
			}
			if scenario == "persistent" {
				retired := corefixture.WaitBinding(t, p, "ticket", old.ID, "revoked")
				require.NotNil(t, retired.Recovery)
				require.NotEmpty(t, retired.Recovery.ReplacementName)
			}
			call := peer.next(t, "turn/start")
			decodeInternalBatch(t, call, update.NotificationEventID)
			if scenario == "temporary" {
				require.Equal(t, old.SessionID, call.session)
				require.Len(t, ticketBindings(t, p), 1)
			} else {
				require.NotEqual(t, old.SessionID, call.session)
				require.Len(t, ticketBindings(t, p), 2)
			}
			call.accept()
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
		})
	}
}

func TestLifecycleNativeCancelReopenAndReplace(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, operatorFile := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	issueBinding, source := nativeWorkIssue(t, f, p, peer, router, "lifecycle-issue")
	issue := startRoleMCP(t, f, issueBinding)
	ticket := mcpWork[core.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "lifecycle-ticket")).Ticket
	dependent := mcpWork[core.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "lifecycle-dependency")).Ticket
	dependent = block(t, issue, dependent, "set-dependency", "Waiting for input")
	completed := mcpWork[core.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "existing-result")).Ticket
	completed = mcpWork[core.WorkReceipt](t, issue, "complete_ticket", core.TicketRequest{OperationID: "accept-existing", TicketID: completed.ID, ExpectedRevision: completed.Revision, Content: corefixture.WorkContent("Done"), Refs: corefixture.MessageRefs(source.MessageID)}).Ticket

	start := corefixture.StartRequest("first-start", ticket)
	work := mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", start)
	x := work.SessionBinding
	ticketBinding := corefixture.WaitBinding(t, p, "ticket", x.ID, "ready")
	ticketMCP := startRoleMCP(t, f, ticketBinding)
	ticketToken := corefixture.RoleToken(t, f, ticketBinding)
	inFlight := peer.next(t, "turn/start")
	defer func() {
		select {
		case inFlight.answer <- nativeSubmitAnswer{}:
		default:
		}
	}()
	require.Equal(t, ticketBinding.SessionID, inFlight.session)
	decodeInternalBatch(t, inFlight, x.StartEventID)
	cancel := corefixture.TicketLifecycle("cancel-in-flight", work.Ticket)
	canceled := mcpWork[core.WorkReceipt](t, issue, "cancel_ticket", cancel)
	require.Equal(t, canceled, mcpWork[core.WorkReceipt](t, issue, "cancel_ticket", cancel))
	require.Equal(t, "canceled", canceled.Ticket.Status)
	require.Empty(t, canceled.Ticket.CurrentSessionBindingID)
	require.Equal(t, "requested", canceled.SessionBinding.Stop.Status)
	reopen := reopenRequest("open-ticket", canceled.Ticket)
	reopened := mcpWork[core.WorkReceipt](t, issue, "reopen_ticket", reopen)
	require.Equal(t, reopened, mcpWork[core.WorkReceipt](t, issue, "reopen_ticket", reopen))
	require.Equal(t, "pending", reopened.Ticket.Status)
	require.Nil(t, reopened.SessionBinding)
	require.Equal(t, work, mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", start))
	nextStart := corefixture.StartRequest("second-start", reopened.Ticket)
	mcpWorkError(t, ticketMCP, "get_ticket", "stale_binding", struct{}{})
	require.Len(t, ticketBindings(t, p), 1)
	require.Equal(t, dependent, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+dependent.ID))
	inFlight.accept()
	require.Empty(t, corefixture.WaitWorkEvent(t, p, x.StartEventID, "superseded").SentAt)
	stop := corefixture.WaitObservedStop(t, p, "session-bindings", x.ID)
	require.Equal(t, "controlAcknowledged", stop.Receipt.Result)
	require.Equal(t, "idle", stop.Observation.State)
	require.Equal(t, "unknown", stop.WorkState)
	examination := inspectRoleBinding(t, p, operatorFile, ticketBinding.ID)
	require.Equal(t, ticketBinding.SessionID, examination.SessionBinding.SessionID)
	require.Equal(t, "revoked", examination.SessionBinding.State)
	require.Equal(t, "unknown", examination.SessionBinding.Stop.WorkState)
	require.Nil(t, examination.SessionBinding.Close)

	opToken, err := os.ReadFile(operatorFile)
	require.NoError(t, err)
	operatorPath := "/apis/core/v1/session-bindings/" + ticketBinding.ID
	for _, token := range []string{"", f.Token, ticketToken} {
		status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, operatorPath+"/runtime-evidence", token, nil)
		errorCode(t, status, data, http.StatusUnauthorized, "unauthorized")
		status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, operatorPath+"/recoveries", token, nil)
		errorCode(t, status, data, http.StatusUnauthorized, "unauthorized")
	}
	status, evidence := corefixture.Request(t, http.MethodGet, p.Endpoint, operatorPath+"/runtime-evidence", string(opToken), nil)
	require.Equal(t, http.StatusOK, status, "%s", evidence)
	var viaResource core.SessionBindingInspection
	require.NoError(t, json.Unmarshal(evidence, &viaResource))
	require.Equal(t, examination.SessionBinding, viaResource.SessionBinding)
	plain := map[string]any{
		"operationId": "unsafe-detach", "mode": "settle", "acceptPossibleDuplicate": true,
		"reconciliation": "Inspected the original binding and native ownership",
	}
	status, data := corefixture.Request(t, http.MethodPost, p.Endpoint, operatorPath+"/recoveries", string(opToken), plain)
	errorCode(t, status, data, http.StatusConflict, "failed_precondition")
	require.Equal(t, "blocked", inspectRoleBinding(t, p, operatorFile, ticketBinding.ID).SessionBinding.Recovery.Status)
	old := corefixture.RecoveryFor("close-first-runtime", "replace", ticketBinding.ID)
	old.StopRuntime = true
	release := corefixture.RecoverRoleBinding(t, p, operatorFile, old)
	require.Equal(t, "runtime_stopped", release.Close.Method)
	require.False(t, release.Close.Reusable)
	plain["operationId"], plain["mode"], plain["stopRuntime"] = old.OperationID, old.Mode, true
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, operatorPath+"/recoveries", string(opToken), plain)
	require.Equal(t, http.StatusOK, status, "%s", data)
	var replay core.Recovery
	require.NoError(t, json.Unmarshal(data, &replay))
	require.Equal(t, release, replay)
	plain["sessionBindingId"] = issueBinding.ID
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, operatorPath+"/recoveries", string(opToken), plain)
	errorCode(t, status, data, http.StatusBadRequest, "invalid_argument")
	select {
	case <-peer.released:
	case <-time.After(4 * time.Second):
		t.Fatal("old native app-server connection never released")
	}
	var previous resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: ticketBinding.SessionID}, &previous))
	require.Equal(t, "offline", string(previous.Status.State))

	nextStart.Content = corefixture.WorkContent("Verify the replacement build")
	next := mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", nextStart)
	nextBinding := corefixture.WaitBinding(t, p, "ticket", next.SessionBinding.ID, "ready")
	require.Equal(t, x.Generation+1, next.SessionBinding.Generation)
	require.NotEqual(t, ticketBinding.SessionID, nextBinding.SessionID)
	nextInput := peer.next(t, "turn/start")
	require.Equal(t, nextBinding.SessionID, nextInput.session)
	require.Equal(t, "ticket_session_started", decodeInternalBatch(t, nextInput, next.SessionBinding.StartEventID)[0].Kind)
	current := corefixture.RoleWork[core.WorkReceipt](t, p, corefixture.RoleToken(t, f, nextBinding), "get_ticket", struct{}{})
	require.Equal(t, next.SessionBinding.ID, current.Ticket.CurrentSessionBindingID)
	require.Contains(t, nextInput.text, "Verify the replacement build")
	nextInput.accept()
	corefixture.WaitWorkEvent(t, p, next.SessionBinding.StartEventID, "sent")
	dispatches, _ := conversationPage(t, p, url.Values{
		"issueId": {issueBinding.OwnerID}, "filter": {"ticket_session_dispatch"},
	})
	require.Len(t, dispatches, 2)
	for i, binding := range []*core.SessionBinding{next.SessionBinding, x} {
		require.Equal(t, "ticket_session_dispatch/"+binding.StartEventID, dispatches[i].ID)
		require.Equal(t, "ticket_session_started", dispatches[i].DispatchKind)
		require.Equal(t, ticket.ID, dispatches[i].TicketID)
		require.Equal(t, binding.ID, dispatches[i].SessionBindingID)
	}
	mcpWorkError(t, ticketMCP, "get_ticket", "stale_binding", struct{}{})
	for tool, args := range map[string]any{
		"reply_issue":          core.ReplyIssueRequest{Content: corefixture.MarkdownReply("Stale")},
		"get_internal_event":   map[string]string{"event_id": x.StartEventID},
		"list_internal_events": map[string]string{"issueId": issueBinding.OwnerID},
		"get_trigger_message":  map[string]string{"messageId": source.MessageID},
	} {
		status, data = corefixture.RequestMCPTool(t, p.Endpoint, tool, ticketToken, args)
		errorCode(t, status, data, http.StatusConflict, "stale_binding")
	}
	mcpWorkError(t, ticketMCP, "reply_issue", "stale_binding", core.ReplyIssueRequest{Content: corefixture.MarkdownReply("late")})
	require.Equal(t, next.SessionBinding.ID, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID).CurrentSessionBindingID)
	waitTicketObservation(t, p, next.SessionBinding, "observing")
	nextInput.end("turn-" + nextInput.session)
	ended := waitTicketObservation(t, p, next.SessionBinding, "ended")
	reminder := checkReminderCall(t, peer, nextBinding, ended)
	reminder.answer <- nativeSubmitAnswer{workID: "replacement-binding-reminder"}
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent")
	require.Empty(t, corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+x.ID).ReminderEventID)
	t.Log("The replacement SessionBinding waits for a fresh reply.")

	// Cancel the Issue while it, and a Ticket Session, have active native work.
	incoming := corefixture.TriggerInput("before-issue-cancel")
	incoming.Message.ThreadID, incoming.ReplyTarget = corefixture.FixtureThreadID("lifecycle-issue"), nil
	activity := corefixture.SubmitTriggerInput(t, p, f, incoming)
	activityInput := peer.next(t, "turn/start")
	decodeInternalBatch(t, activityInput, activity.EventID)
	activityInput.accept()
	corefixture.WaitRouteStatus(t, p, activity.EventID, "sent")
	sleepingTask := mcpWork[core.ScheduledTask](t, issue, "create_scheduled_task", corefixture.ScheduledTaskInput("before-issue-cancel", corefixture.ScheduledTaskLater))
	issueCancel := corefixture.CancelIssue("cancel-issue", 1)
	oldIssue := mcpWork[core.Issue](t, issue, "cancel_issue", issueCancel)
	require.Equal(t, oldIssue, mcpWork[core.Issue](t, issue, "cancel_issue", issueCancel))
	require.Equal(t, "canceled", oldIssue.Status)
	require.Equal(t, "canceled", corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID).Status)
	require.Equal(t, "canceled", corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+dependent.ID).Status)
	require.Equal(t, completed, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+completed.ID))
	mcpWorkError(t, issue, "reopen_issue", "stale_binding", corefixture.ReopenIssue("use-old-issue", oldIssue.Revision))
	require.Equal(t, "unknown", corefixture.WaitObservedStop(t, p, "session-bindings", issueBinding.ID).WorkState)
	require.Equal(t, "unknown", corefixture.WaitObservedStop(t, p, "session-bindings", next.SessionBinding.ID).WorkState)
	follow := corefixture.TriggerInput("after-issue-cancel")
	follow.Message.ThreadID, follow.ReplyTarget = corefixture.FixtureThreadID("lifecycle-issue"), nil
	queued := corefixture.SubmitTriggerInput(t, p, f, follow)
	require.Equal(t, "pending", corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+queued.EventID).Status)
	require.Equal(t, "pending", corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+queued.EventID).Status)
	peer.quiet(t, 250*time.Millisecond)
	issueRecovery := corefixture.RecoveryFor("restore-issue", "settle", issueBinding.ID)
	issueRecovery.StopRuntime = true
	restored := corefixture.RecoverRoleBinding(t, p, operatorFile, issueRecovery)
	require.Len(t, restored.RelatedReleases, 1)
	require.Equal(t, nextBinding.ID, restored.RelatedReleases[0].SessionBindingID)
	retiredBinding := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+nextBinding.ID)
	require.Equal(t, "runtime_stopped", retiredBinding.Close.Method)
	newIssue := corefixture.WaitBinding(t, p, "issue", oldIssue.ID, "ready")
	require.Equal(t, restored.ReplacementSessionBindingID, newIssue.ID)
	require.Equal(t, issueBinding.Generation+1, newIssue.Generation)
	require.NotEqual(t, issueBinding.SessionID, newIssue.SessionID)
	var foundFollowup, foundRecovery bool
	for range 4 {
		call := peer.next(t, "")
		require.Equal(t, newIssue.SessionID, call.session)
		for _, internalEvent := range decodeInternalBatch(t, call) {
			if internalEvent.ID == queued.EventID {
				require.Equal(t, "routed_message", internalEvent.Kind)
				foundFollowup = true
			}
		}
		require.NotContains(t, call.text, "previousSessionBindingId")
		require.NotContains(t, call.text, "internal_info")
		foundRecovery = foundRecovery || strings.Contains(call.text, "binding_recovered")
		call.answer <- nativeSubmitAnswer{complete: true}
		if foundFollowup && foundRecovery {
			break
		}
	}
	require.True(t, foundFollowup)
	require.True(t, foundRecovery)
	corefixture.WaitRouteStatus(t, p, queued.EventID, "sent")
	require.Equal(t, "canceled", corefixture.ReadRecord[core.Issue](t, p, "issues/"+oldIssue.ID).Status)
	newOwner := startRoleMCP(t, f, newIssue)
	mcpWorkError(t, issue, "update_issue_block", "stale_binding", issueBlockArgs("late", oldIssue.Revision, nil))
	for _, reason := range []any{nil, corefixture.MarkdownReply("Waiting")} {
		mcpWorkError(t, newOwner, "update_issue_block", "failed_precondition", issueBlockArgs("late", oldIssue.Revision, reason))
	}
	reopenedIssue := mcpWork[core.Issue](t, newOwner, "reopen_issue", corefixture.ReopenIssue("reopen-issue", oldIssue.Revision))
	require.Equal(t, "active", reopenedIssue.Status)
	require.Equal(t, oldIssue.LifecycleGeneration+1, reopenedIssue.LifecycleGeneration)
	tasks := listIssueScheduledTasks(t, newOwner)
	require.Len(t, tasks, 1)
	taskAfterReopen := tasks[0]
	require.Equal(t, sleepingTask.ID, taskAfterReopen.ID)
	require.Equal(t, "completed", taskAfterReopen.Status)
	require.Empty(t, taskAfterReopen.NextRunAt)
	require.Equal(t, "canceled", corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID).Status)
	require.Len(t, ticketBindings(t, p), 2)
	mcpWorkError(t, issue, "create_ticket", "stale_binding", corefixture.TicketInput(f.Dir, "old-delayed-command"))
	oldTicket := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID)
	openedTicket := mcpWork[core.WorkReceipt](t, newOwner, "reopen_ticket", reopenRequest("reopen-after-issue", oldTicket))
	third := mcpWork[core.WorkReceipt](t, newOwner, "send_to_ticket", corefixture.StartRequest("start-after-issue", openedTicket.Ticket))
	require.Equal(t, next.SessionBinding.Generation+1, third.SessionBinding.Generation)
	thirdBinding := corefixture.WaitBinding(t, p, "ticket", third.SessionBinding.ID, "ready")
	thirdInput := peer.next(t, "turn/start")
	thirdInput.accept()
	require.Equal(t, thirdBinding.SessionID, thirdInput.session)
	decodeInternalBatch(t, thirdInput, third.SessionBinding.StartEventID)
	corefixture.WaitWorkEvent(t, p, third.SessionBinding.StartEventID, "sent")
	for _, path := range []string{"/apis/core/v1/issues/" + oldIssue.ID, "/apis/core/v1/session-bindings/" + newIssue.ID} {
		status, _ = corefixture.Request(t, http.MethodPost, p.Endpoint, path, string(opToken), nil)
		require.Equal(t, http.StatusMethodNotAllowed, status)
	}
	t.Log("An in-flight send stayed superseded; no second authority before verified release. Issue recovery accounted for its retired Ticket Session and allowed a later explicitly started generation.")
}

func startClaudeBindingPeer(t *testing.T) (endpoint string, c *client.Client, native, config, workspace, project string) {
	t.Helper()
	massd := corefixture.BuildMASSD(t)
	temp := t.TempDir()
	native, config = filepath.Join(temp, "native"), filepath.Join(temp, "claude")
	require.NoError(t, os.Mkdir(native, 0o700))
	require.NoError(t, os.Mkdir(config, 0o700))
	peer := filepath.Join(temp, "claude-wire-peer")
	if shared := testpeer.SharedBinary("mass-integration/fixtures/ticket14-recovery-peer"); shared != "" {
		require.NoError(t, testpeer.InstallBinary(shared, peer))
	} else {
		cmd := exec.CommandContext(t.Context(), "go", "build", "-o", peer, "github.com/zoumo/mass/massd/tests/testdata/integration/ticket14-recovery-peer")
		cmd.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	launcher := corefixture.BuildClaudeMCPPeer(t, temp)
	workspace, err := filepath.EvalSymlinks(temp)
	require.NoError(t, err)
	project = filepath.Join(config, "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(workspace, "-"))
	endpoint, c, _ = corefixture.StartNativeMASSD(t, massd, resource.RuntimeSpec{
		Type:  "claude",
		Tools: &runtime.ToolOptions{Elicitation: new(true)},
		Config: runtime.Config{"launch": map[string]any{"executable": launcher, "env": testpeer.RuntimeEnv(map[string]string{
			"PEER_KIND": "claude", "PEER_DIR": native, "WORK_DIR": workspace, "CLAUDE_CONFIG_DIR": config, "SAVED_TRANSCRIPT_DIR": project,
			"CLAUDE_WIRE_PEER": peer, "PEER_CLAUDE_FULL_ACCESS": "1",
		})}},
	})
	return endpoint, c, native, config, workspace, project
}

func TestClaudeRouterReplacesMissingProjectAfterOwnerRelease(t *testing.T) {
	endpoint, c, native, _, workspace, project := startClaudeBindingPeer(t)
	f, _ := routerClaudeFixture(t, endpoint, workspace)
	p := f.Start()
	original := corefixture.WaitBinding(t, p, "router", "", "ready")
	handled := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("claude-router-already-handled"))
	sent := corefixture.WaitRouteStatus(t, p, handled.EventID, "sent")
	request := core.RouteRequest{
		OperationID: "claude-router-already-handled", Reason: "Already handled",
		MessageIDs: []string{handled.MessageID}, RequestEventIDs: map[string]string{handled.MessageID: handled.EventID},
	}
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, original), request)
	require.NotEmpty(t, decision.ID)
	handledRecord := corefixture.ReadRecord[map[string]any](t, p, "trigger-messages/"+handled.MessageID)
	require.Equal(t, "ignored", handledRecord["routing"].(map[string]any)["state"])
	originalTranscript := filepath.Join(project, original.SessionID+".jsonl")
	require.Eventually(t, func() bool {
		_, err := os.Stat(originalTranscript)
		return err == nil
	}, 5*time.Second, 25*time.Millisecond)
	stopRouterRuntime(t, c, original)
	require.NoError(t, os.Remove(originalTranscript))
	ref := resource.SessionRef{SessionID: original.SessionID}

	message := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("claude-router-recovery"))
	require.Eventually(t, func() bool {
		return corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID).State == "revoked"
	}, 10*time.Second, 25*time.Millisecond)
	replacement := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, original.Generation+1, replacement.Generation)
	require.Equal(t, original.ID, replacement.PreviousSessionBindingID)
	require.NotEqual(t, original.SessionID, replacement.SessionID)
	require.NotEqual(t, original.SessionUID, replacement.SessionUID)
	var oldSession resource.Session
	require.NoError(t, c.GetSession(t.Context(), ref, &oldSession))
	require.Equal(t, "offline", string(oldSession.Status.State))
	require.Equal(t, resource.SessionReasonRecoveryMissing, oldSession.Status.Reason)
	retired := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID)
	require.Equal(t, "revoked", retired.State)
	require.NotNil(t, retired.Close)
	require.Equal(t, resource.SessionReasonRecoveryMissing, retired.Close.Method)
	require.False(t, retired.Close.Reusable)

	continued := corefixture.WaitRouteStatus(t, p, message.EventID, "sent")
	waitingRecord := corefixture.ReadRecord[map[string]any](t, p, "trigger-messages/"+message.MessageID)
	require.Equal(t, "pending", waitingRecord["routing"].(map[string]any)["state"])
	p.Stop(t, false)
	p = f.Start()
	reopened := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, replacement.ID, reopened.ID)
	require.Equal(t, replacement.Generation, reopened.Generation)
	require.Equal(t, replacement.SessionID, reopened.SessionID)
	require.Equal(t, replacement.SessionUID, reopened.SessionUID)
	require.Len(t, corefixture.Bindings(t, p), 2)
	require.Equal(t, "revoked", corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID).State)
	require.Equal(t, handledRecord, corefixture.ReadRecord[map[string]any](t, p, "trigger-messages/"+handled.MessageID))
	require.Equal(t, waitingRecord, corefixture.ReadRecord[map[string]any](t, p, "trigger-messages/"+message.MessageID))
	require.Equal(t, sent, corefixture.WaitRouteStatus(t, p, handled.EventID, "sent"))
	require.Equal(t, continued, corefixture.WaitRouteStatus(t, p, message.EventID, "sent"))
	require.Equal(t, []string{original.SessionID}, routerEventSessions(t, native, handled.EventID))
	require.Equal(t, []string{replacement.SessionID}, routerEventSessions(t, native, message.EventID))
}

func TestLifecycleClaudeReusesClosedSessionWithFreshMCP(t *testing.T) {
	endpoint, c, native, _, workspace, project := startClaudeBindingPeer(t)
	require.NoError(t, os.MkdirAll(project, 0o700))
	f, operatorFile := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("claude-reuse"))
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	decision := mcpWork[core.RouteDecision](t, router, "route_trigger_messages", corefixture.NewRoute("claude-reuse", workspace, source))
	issueBinding := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	issue := startRoleMCP(t, f, issueBinding)
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", decision.Targets[0].IssueID)
	create := corefixture.TicketInput(workspace, "claude-ticket")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := mcpWork[core.WorkReceipt](t, issue, "create_ticket", create)
	old := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	oldProcess := startRoleMCP(t, f, old)
	oldCredential := corefixture.RoleToken(t, f, old)
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	observed := waitTicketObservation(t, p, work.SessionBinding, "ended")
	require.Equal(t, "claude", observed.WorkObservation.Provider)
	require.Equal(t, "idle", observed.WorkObservation.End.Reason)
	require.True(t, observed.WorkObservation.Continuous)
	require.Equal(t, "already_scheduled", observed.ReminderEligibility)
	require.True(t, observed.ReminderScheduled)
	reminder := corefixture.WaitWorkEvent(t, p, observed.ReminderEventID, "sent")
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	readTrace := func() string {
		raw, _ := os.ReadFile(filepath.Join(native, "wire.jsonl"))
		return string(raw)
	}
	nativeInput := func(sessionID, eventID string) (int, string) {
		t.Helper()
		require.NotEmpty(t, eventID)
		for line := range strings.SplitSeq(readTrace(), "\n") {
			var row struct {
				Method string
				PID    int
				Params struct{ SessionID, Text, Submission string }
			}
			if json.Unmarshal([]byte(line), &row) == nil && row.Method == "input" && row.Params.SessionID == sessionID &&
				strings.Contains(row.Params.Text, eventID) {
				require.Positive(t, row.PID)
				require.NotEmpty(t, row.Params.Submission)
				return row.PID, row.Params.Submission
			}
		}
		t.Fatalf("missing Claude input for event %s", eventID)
		return 0, ""
	}
	checkStart := func(binding core.SessionBinding, observed bindingObservation) (int, string) {
		t.Helper()
		observation := observed.WorkObservation
		require.Equal(t, binding.ID, observation.SessionBindingID)
		require.Equal(t, binding.Generation, observation.Generation)
		require.Equal(t, binding.SessionID, observation.SessionID)
		require.Equal(t, binding.SessionUID, observation.SessionUID)
		require.Equal(t, binding.StartEventID, observation.WorkEventID)
		pid, submission := nativeInput(binding.SessionID, binding.StartEventID)
		// A reminder can become the latest execution for the same work event.
		execution := submission
		if observation.ExecutionEventID != binding.StartEventID {
			require.Equal(t, observed.ReminderEventID, observation.ExecutionEventID)
			_, execution = nativeInput(binding.SessionID, observation.ExecutionEventID)
		}
		// Claude can observe idle before the write settles, clearing the interrupt target.
		if observation.WorkID != "" {
			require.Equal(t, execution, observation.WorkID)
		}
		return pid, submission
	}
	nativePID, firstSubmission := checkStart(old, observed)
	require.Contains(t, string(reminder.Content.Data), "reply_issue")
	require.NoError(t, syscall.Kill(nativePID, 0))
	for _, want := range []struct{ id, tool string }{
		{routerBinding.ID, "list_issues"},
		{issueBinding.ID, "get_issue"},
		{old.ID, "get_ticket"},
	} {
		require.Eventually(t, func() bool {
			raw, err := os.ReadFile(filepath.Join(native, "mcp.jsonl"))
			if err != nil {
				return false
			}
			for line := range strings.SplitSeq(string(raw), "\n") {
				var row struct {
					MCPPath         string
					Tool            string
					ProtocolVersion string
					Binding         struct{ ID string }
				}
				if json.Unmarshal([]byte(line), &row) == nil && row.Binding.ID == want.id && row.Tool == want.tool {
					require.Equal(t, "/apis/mcp/core_tools", row.MCPPath)
					require.Equal(t, corefixture.MCPTestProtocolVersion, row.ProtocolVersion)
					return true
				}
			}
			return false
		}, 5*time.Second, 25*time.Millisecond, "native client must call %s for binding %s", want.tool, want.id)
	}
	findMCP := func(want string) bool {
		raw, err := os.ReadFile(filepath.Join(native, "mcp.jsonl"))
		if err != nil {
			return false
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			var row struct {
				Method            string
				NativePID         int
				QuestionsDisabled bool
			}
			if json.Unmarshal([]byte(line), &row) == nil && row.NativePID == nativePID && row.Method == want {
				if want == "opened" {
					require.True(t, row.QuestionsDisabled, "Claude launch must disallow AskUserQuestion")
				}
				return true
			}
		}
		return false
	}
	require.True(t, findMCP("opened"))
	canceled := mcpWork[core.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("claude-cancel", work.Ticket))
	_ = corefixture.WaitObservedStop(t, p, "session-bindings", work.SessionBinding.ID)
	req := corefixture.RecoveryFor("close-claude-session", "settle", old.ID)
	closed := corefixture.RecoverRoleBinding(t, p, operatorFile, req)
	require.Equal(t, "native_session_closed", closed.Close.Method)
	require.True(t, closed.Close.Reusable)
	require.ErrorIs(t, syscall.Kill(nativePID, 0), syscall.ESRCH)
	require.True(t, findMCP("released"))
	var released resource.Session
	require.NoError(t, c.GetSession(t.Context(), resource.SessionRef{SessionID: old.SessionID}, &released))
	require.Equal(t, "offline", string(released.Status.State))
	reopened := mcpWork[core.WorkReceipt](t, issue, "reopen_ticket", reopenRequest("claude-reopen", canceled.Ticket))
	next := mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", corefixture.StartRequest("claude-start-new-generation", reopened.Ticket))
	require.Equal(t, work.Ticket.ID, work.SessionBinding.OwnerID)
	require.Equal(t, 1, work.SessionBinding.Generation)
	require.Equal(t, work.Ticket.ID, next.SessionBinding.OwnerID)
	require.Equal(t, 2, next.SessionBinding.Generation)
	replayed := mcpWork[core.WorkReceipt](t, issue, "create_ticket", create)
	require.Equal(t, work.Ticket.ID, replayed.Ticket.ID)
	require.Equal(t, work, replayed)
	require.Equal(t, work.SessionBinding.ID, replayed.SessionBinding.ID)
	fresh := corefixture.WaitBinding(t, p, "ticket", next.SessionBinding.ID, "ready")
	require.Equal(t, old.SessionID, fresh.SessionID)
	require.Equal(t, old.SessionUID, fresh.SessionUID)
	require.True(t, fresh.ReusedSession)
	require.Equal(t, old.Generation+1, fresh.Generation)
	require.Contains(t, readTrace(), `"method":"full_access","params":{"resumed":false,"sessionId":"`+old.SessionID+`"}`)
	require.Contains(t, readTrace(), `"method":"full_access","params":{"resumed":true,"sessionId":"`+old.SessionID+`"}`)
	require.NotEqual(t, oldCredential, corefixture.RoleToken(t, f, fresh))
	require.Eventually(t, func() bool {
		raw, err := os.ReadFile(filepath.Join(native, "mcp.jsonl"))
		return err == nil && strings.Contains(string(raw), `"id":"`+fresh.ID+`"`)
	}, 5*time.Second, 25*time.Millisecond, "resumed native client must authenticate as the new binding")
	current := startRoleMCP(t, f, fresh)
	require.Equal(t, next.SessionBinding.ID, mcpWork[core.WorkReceipt](t, current, "get_ticket", struct{}{}).Ticket.CurrentSessionBindingID)
	mcpWorkError(t, oldProcess, "get_ticket", "stale_binding", struct{}{})
	replyReq := core.ReplyIssueRequest{OperationID: "reply", Content: corefixture.MarkdownReply("Done")}
	mcpWorkError(t, oldProcess, "reply_issue", "stale_binding", replyReq)
	reply := mcpWork[core.ReplyReceipt](t, current, "reply_issue", replyReq)
	require.Equal(t, reply, mcpWork[core.ReplyReceipt](t, current, "reply_issue", replyReq))
	corefixture.WaitWorkEvent(t, p, next.SessionBinding.StartEventID, "sent")
	resumed := waitTicketObservation(t, p, next.SessionBinding, "ended")
	require.NotEqual(t, old.ID, fresh.ID)
	require.NotEqual(t, old.StartEventID, fresh.StartEventID)
	_, resumedSubmission := checkStart(fresh, resumed)
	require.NotEqual(t, firstSubmission, resumedSubmission)
	mcpWork[core.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel-resumed", next.Ticket))
	corefixture.WaitObservedStop(t, p, "session-bindings", next.SessionBinding.ID)
	settled := corefixture.RecoverRoleBinding(t, p, operatorFile, corefixture.RecoveryFor("settle-resumed", "settle", fresh.ID))
	require.True(t, settled.Close.Reusable)
	reviewRequest := corefixture.TicketInput(workspace, "review")
	reviewRequest.Template = "review"
	reviewRequest.Content = corefixture.WorkContent("Review")
	review := mcpWork[core.WorkReceipt](t, issue, "create_ticket", reviewRequest)
	reviewBinding := corefixture.WaitBinding(t, p, "ticket", review.SessionBinding.ID, "ready")
	require.NotEqual(t, fresh.SessionID, reviewBinding.SessionID)
	require.NotEqual(t, fresh.SessionUID, reviewBinding.SessionUID)
	require.False(t, reviewBinding.ReusedSession)
	require.Equal(t, corefixture.ReviewModel, reviewBinding.ExecutionProfile)
	require.Equal(t, corefixture.ReviewModel, review.Ticket.ExecutionProfile)
	var reviewSession resource.Session
	require.NoError(t, c.GetSession(t.Context(), resource.SessionRef{SessionID: reviewBinding.SessionID}, &reviewSession))
	require.Equal(t, &runtime.InitialSessionConfig{Model: corefixture.ReviewModel.Model, PermissionPreset: agent.PermissionPresetFullAccess}, reviewSession.Spec.Config)
	require.Equal(t, &runtime.ToolOptions{Elicitation: new(false)}, reviewSession.Spec.Tools)
	require.Equal(t, &agent.EffectiveTools{}, reviewSession.Status.EffectiveTools)
	historical := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+next.SessionBinding.ID)
	require.Equal(t, fresh.SessionID, historical.SessionID)
	require.Equal(t, corefixture.TicketModel, historical.ExecutionProfile)
	t.Logf("Claude native PID %d exited before offline readback. Matching parameters resumed the same Session with a fresh HTTP MCP token, and a new profile created a separate Session.", nativePID)

	reviewStart := corefixture.WaitWorkEvent(t, p, review.SessionBinding.StartEventID, "sent")
	reviewRef := resource.SessionRef{SessionID: reviewBinding.SessionID}
	require.NoError(t, c.CloseSession(t.Context(), reviewRef, &released))
	require.Equal(t, resource.SessionReasonOwnerReleased, released.Status.Reason)
	reviewUpdate := mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", core.TicketRequest{
		OperationID: "claude-normal-resume", TicketID: review.Ticket.ID, ExpectedRevision: review.Ticket.Revision,
		Content: corefixture.WorkContent("Continue reviewing after closing the Session."),
	})
	corefixture.WaitWorkEvent(t, p, reviewUpdate.NotificationEventID, "sent")
	reattached := corefixture.WaitBinding(t, p, "ticket", review.SessionBinding.ID, "ready")
	require.Equal(t, reviewBinding.SessionID, reattached.SessionID)
	require.Equal(t, reviewBinding.SessionUID, reattached.SessionUID)
	require.Contains(t, readTrace(), `"method":"full_access","params":{"resumed":true,"sessionId":"`+reattached.SessionID+`"}`)
	require.Equal(t, reviewStart, corefixture.WaitWorkEvent(t, p, review.SessionBinding.StartEventID, "sent"))

	require.NoError(t, c.CloseSession(t.Context(), reviewRef, &released))
	require.NoError(t, os.Remove(filepath.Join(project, reviewBinding.SessionID+".jsonl")))
	lostReview := mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", core.TicketRequest{
		OperationID: "claude-replace-missing-transcript", TicketID: review.Ticket.ID, ExpectedRevision: reviewUpdate.Ticket.Revision,
		Content: corefixture.WorkContent("Continue the review with the latest goal."),
	})
	retired := corefixture.WaitBinding(t, p, "ticket", reattached.ID, "revoked")
	require.NotNil(t, retired.Recovery)
	replacement := corefixture.WaitBinding(t, p, "ticket", retired.Recovery.ReplacementSessionBindingID, "ready")
	require.NotEqual(t, reattached.SessionID, replacement.SessionID)
	require.NotEqual(t, reattached.SessionUID, replacement.SessionUID)
	corefixture.WaitWorkEvent(t, p, lostReview.NotificationEventID, "sent")
	require.NoError(t, c.GetSession(t.Context(), reviewRef, &released))
	require.Equal(t, resource.SessionReasonRecoveryMissing, released.Status.Reason)
}

func TestIssueLifecycleCancelRollsBackTicketStopsAndEvents(t *testing.T) {
	for _, status := range []string{"active", "blocked"} {
		t.Run(status, func(t *testing.T) { testIssueCancelRollback(t, status) })
	}
}

func testIssueCancelRollback(t *testing.T, status string) {
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	binding, token := workBoundaryIssue(t, f, p)
	issue := startRoleMCP(t, f, binding)
	original := mcpWork[core.Issue](t, issue, "get_issue", struct{}{})
	if status == "blocked" {
		original = mcpWork[core.Issue](t, issue, "update_issue_block", issueBlockArgs("wait", original.Revision, corefixture.MarkdownReply("Await approval")))
	}
	require.Equal(t, status, original.Status)
	create := corefixture.TicketInput(f.Dir, "cancel-active")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	started := mcpWork[core.WorkReceipt](t, issue, "create_ticket", create)
	corefixture.WaitWorkEvent(t, p, started.SessionBinding.StartEventID, "sent")
	ticket := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "ticket", started.SessionBinding.ID, "ready"))
	reply := mcpWork[core.ReplyReceipt](t, ticket, "reply_issue", core.ReplyIssueRequest{OperationID: "progress", Content: corefixture.MarkdownReply("Checks passed")})
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
	active := mcpWork[core.Ticket](t, issue, "get_ticket", map[string]string{"ticketId": started.Ticket.ID})
	require.Equal(t, original, mcpWork[core.Issue](t, issue, "get_issue", struct{}{}))
	dependent := mcpWork[core.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "cancel-dependent")).Ticket
	dependent = block(t, issue, dependent, "block-on-active", "Waiting for input")
	pending := mcpWork[core.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "cancel-pending")).Ticket
	mcpWorkError(t, issue, "complete_issue", "failed_precondition", corefixture.CompleteIssue("unfinished", original.Revision, "notes.txt"))

	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_cancel BEFORE INSERT ON internal_events WHEN NEW.kind='ticket_canceled' BEGIN SELECT RAISE(ABORT,'cancel'); END`)
	require.NoError(t, err)
	cancel := corefixture.CancelIssue("cancel-issue-at-once", original.Revision)
	mcpWorkError(t, issue, "cancel_issue", "unavailable", cancel)
	_, err = db.ExecContext(t.Context(), "DROP TRIGGER reject_cancel")
	require.NoError(t, err)
	require.Equal(t, original, mcpWork[core.Issue](t, issue, "get_issue", struct{}{}))
	for _, before := range []core.Ticket{active, dependent, pending} {
		require.Equal(t, before, mcpWork[core.Ticket](t, issue, "get_ticket", map[string]string{"ticketId": before.ID}))
	}
	for _, id := range []string{binding.ID, started.SessionBinding.ID} {
		current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+id)
		require.NotEqual(t, "revoked", current.State)
		require.Nil(t, current.Stop)
	}
	require.Empty(t, internalRows(t, f, "kind IN ('ticket_canceled','issue_canceled')"))

	canceled := mcpWork[core.Issue](t, issue, "cancel_issue", cancel)
	require.Equal(t, "canceled", canceled.Status)
	require.Equal(t, cancel["content"], *canceled.StatusContent)
	for _, before := range []core.Ticket{active, dependent, pending} {
		after := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+before.ID)
		require.Equal(t, "canceled", after.Status)
		require.Equal(t, before.Revision+1, after.Revision)
		require.Equal(t, *after.StatusContent, *canceled.StatusContent)
		require.Empty(t, after.CurrentSessionBindingID)
	}
	for _, id := range []string{binding.ID, started.SessionBinding.ID} {
		retired := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+id)
		require.Equal(t, "revoked", retired.State)
		require.NotNil(t, retired.Stop)
		require.NotEmpty(t, retired.Stop.RequestedAt)
	}
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_canceled"), 3)
	p.Stop(t, false)
	p = f.Start()
	require.Equal(t, canceled, corefixture.RoleWork[core.Issue](t, p, token, "cancel_issue", cancel))
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_canceled"), 3)
	require.Equal(t, canceled, corefixture.ReadRecord[core.Issue](t, p, "issues/"+binding.OwnerID))
}
