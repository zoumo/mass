package core_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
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

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func inspectRoleBinding(t *testing.T, p *corefixture.Process, operatorFile, id string) coreserver.SessionBindingInspection {
	t.Helper()
	cmd := corefixture.Command(t.Context(), corefixture.BuildCoreWithGates(t), "inspect-session-binding", id, "--endpoint", p.Endpoint, "--operator-token-file", operatorFile)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	var inspection coreserver.SessionBindingInspection
	require.NoError(t, json.Unmarshal(out, &inspection))
	return inspection
}

func TestTicketSessionRecoveryThroughMassd(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
	endpoint, massd, factory := startRecoveryMASS(t, t.TempDir(), "", &spec)
	peer.mass = massd
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	issueBinding, source := nativeWorkIssue(t, f, p, peer, router, "ticket-recovery")
	issue := startRoleMCP(t, f, issueBinding)
	create := corefixture.TicketInput(f.Dir, "recoverable-ticket")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	create.Refs = corefixture.MessageRefs(source.MessageID)
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	old := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	ticketMCP := startRoleMCP(t, f, old)
	first := peer.next(t, "turn/start")
	assertPublicRefs(t, decodeInternalBatch(t, first, work.SessionBinding.StartEventID)[0], create.Refs)
	require.NotContains(t, first.text, "Original input ticket-recovery")
	first.accept()
	sent := corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	history := mcpWork[ticketpkg.ReplyReceipt](t, ticketMCP, "reply_issue", ticketpkg.ReplyIssueRequest{OperationID: "retain-progress", Content: corefixture.MarkdownReply("Original output")})
	report := peer.next(t, "turn/start")
	decodeInternalBatch(t, report, history.EventID)
	report.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitWorkEvent(t, p, history.EventID, "sent")
	ticket := mcpWork[ticketpkg.WorkReceipt](t, ticketMCP, "get_ticket", struct{}{}).Ticket
	ref := resource.SessionRef{Namespace: old.Namespace, Name: old.Name}
	var original rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&original)(massd.GetSessionV7(t.Context(), ref)))
	var closed rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&closed)(massd.CloseSessionV7(t.Context(), ref, nil)))
	require.Equal(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
	gate := &nativeOpenGate{entered: make(chan struct{}), release: make(chan struct{})}
	peer.resumeGates.Store(peer.nativeID(t, old.SessionID), gate)
	continued := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", ticketpkg.TicketRequest{
		OperationID: "resume-ticket", TicketID: ticket.ID, ExpectedRevision: ticket.Revision,
		Content: corefixture.WorkContent("Resume the same Ticket Session using the saved workspace."),
	})
	select {
	case <-gate.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("Core did not resume the original Session")
	}
	var opening rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&opening)(massd.GetSessionV7(t.Context(), ref)))
	require.Equal(t, "opening", string(opening.Status.State))
	unrelated := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("unrelated-during-resume"))
	routerInput := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, routerBinding.SessionID), routerInput.session)
	decodeInternalBatch(t, routerInput, unrelated.EventID)
	routerInput.accept()
	corefixture.WaitRouteStatus(t, p, unrelated.EventID, "sent")
	require.Eventually(t, func() bool {
		binding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+old.ID)
		return binding.State == "pending" && strings.HasPrefix(binding.LastError, "session_prepare_")
	}, 10*time.Second, 25*time.Millisecond, "Core should record its resume timeout before the late response")
	require.Len(t, ticketBindings(t, p), 1)
	close(gate.release)
	update := peer.next(t, "turn/start")
	require.Equal(t, original.Status.Agent.SessionID, update.session)
	decodeInternalBatch(t, update, continued.NotificationEventID)
	update.answer <- nativeSubmitAnswer{workID: "continued"}

	corefixture.WaitWorkEvent(t, p, continued.NotificationEventID, "sent")
	resumed := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	require.Equal(t, old.SessionID, resumed.SessionID)
	require.Equal(t, old.Namespace+"/"+old.Name, resumed.Namespace+"/"+resumed.Name)
	var applied rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&applied)(massd.GetSessionV7(t.Context(), ref)))
	require.Equal(t, original.Spec, applied.Spec)
	require.Equal(t, sent, corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent"))

	reply := mcpWork[ticketpkg.ReplyReceipt](t, ticketMCP, "reply_issue", ticketpkg.ReplyIssueRequest{OperationID: "continued", Content: corefixture.MarkdownReply("done")})
	deliverReminderTestReply(t, p, peer, issueBinding)
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
	update.end("continued")
	require.NoError(t, rpcfixture.SaveResult(&closed)(massd.CloseSessionV7(t.Context(), ref, nil)))
	factory.markMissing(t, massd, old)
	request := corefixture.StartRequest("lost", continued.Ticket)
	request.Refs = corefixture.MessageRefs(source.MessageID)
	request.Refs[0].Inline = true
	lost := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", request)
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+old.ID)
		return current.State == "pending" && current.Recovery != nil && current.Recovery.ReplacementSessionBindingID == ""
	}, 6*time.Second, 50*time.Millisecond)
	corefixture.WaitWorkEvent(t, p, lost.NotificationEventID, "pending")
	require.Eventually(t, func() bool {
		return rpcfixture.SaveResult(&closed)(massd.GetSessionV7(t.Context(), ref)) == nil && closed.Status.Reason == resource.SessionReasonRecoveryMissing
	}, 8*time.Second, 50*time.Millisecond)
	require.Len(t, ticketBindings(t, p), 1)
	peer.quiet(t, 300*time.Millisecond)
}

func TestTicketRecoveryRestartRejectsUnisolatedReplacement(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
	endpoint, massd, factory := startRecoveryMASS(t, t.TempDir(), "", &spec)
	peer.mass = massd
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, owner := startReminderIssue(t, f, p, peer)
	work, old, first := startReminderWorker(t, f, p, peer, issue)
	first.answer <- nativeSubmitAnswer{workID: "finished"}
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	submitObservationReply(t, f, p, old, "finished")
	deliverReminderTestReply(t, p, peer, owner)
	first.end("finished")
	var closed rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&closed)(massd.CloseSessionV7(t.Context(), resource.SessionRef{Namespace: old.Namespace, Name: old.Name}, nil)))
	factory.markMissing(t, massd, old)
	update := updateReminderWork(t, issue, work)
	require.Eventually(t, func() bool {
		var state rpcwire.SessionV7
		return rpcfixture.SaveResult(&state)(massd.GetSessionV7(t.Context(), resource.SessionRef{Namespace: old.Namespace, Name: old.Name})) == nil && state.Status.Reason == resource.SessionReasonRecoveryMissing
	}, 8*time.Second, 50*time.Millisecond)
	before := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+old.ID)
	require.NotNil(t, before.Recovery)
	p.Stop(t, true)
	p = f.Start()
	corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "pending")
	peer.quiet(t, 1200*time.Millisecond)
	after := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+old.ID)
	require.NotNil(t, after.Recovery)
	require.Equal(t, before.Recovery.ID, after.Recovery.ID)
	require.Empty(t, after.Recovery.ReplacementSessionBindingID)
	require.Len(t, ticketBindings(t, p), 1)
}

func TestTicketRecoveryBlocksCodexHandoffAfterReply(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
	endpoint, massd, _ := startRecoveryMASS(t, t.TempDir(), "", &spec)
	peer.mass = massd
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "conflict", runtime.ResumeReasonCapacity, method == "session/resume"
	}, nil)
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	issue, owner := startReminderIssue(t, f, p, peer)
	work, old, reply := startAnsweredTicket(t, f, p, peer, issue, owner)
	done := mcpWork[ticketpkg.WorkReceipt](t, issue, "complete_ticket", acceptance("accept", work.Ticket, reply.EventID))
	corefixture.WaitObservedStop(t, p, "session-bindings", old.ID)
	var original rpcwire.SessionV7
	ref := resource.SessionRef{Namespace: old.Namespace, Name: old.Name}
	require.NoError(t, rpcfixture.SaveResult(&original)(massd.GetSessionV7(t.Context(), ref)))
	reopened := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", corefixture.StartRequest("resume-with-work", done.Ticket))
	require.True(t, reopened.SessionBinding.HandoffPending)
	var current sessionpkg.SessionBinding
	require.Eventually(t, func() bool {
		current = corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+reopened.SessionBinding.ID)
		return current.State == "pending" && strings.Contains(current.LastError, "operator_review_required")
	}, 20*time.Second, 100*time.Millisecond)
	require.True(t, current.HandoffPending)
	require.Contains(t, current.LastError, "session_writer_unconfirmed")
	require.NotNil(t, current.Recovery)
	require.NotEmpty(t, current.Recovery.ResumeStartedAt)
	require.Equal(t, old.ID, reopened.SessionBinding.ID)
	require.Len(t, ticketBindings(t, p), 1)
	var observed rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&observed)(massd.GetSessionV7(t.Context(), ref)))
	require.Equal(t, original.Spec, observed.Spec)
	require.Equal(t, original.Status.Reason, observed.Status.Reason)
	corefixture.WaitWorkEvent(t, p, reopened.NotificationEventID, "pending")
	peer.quiet(t, 250*time.Millisecond)
}

func TestTicketRecoveryDeadline(t *testing.T) {
	for _, scenario := range []string{"temporary", "persistent", "writer_unconfirmed", "chat_after_end", "forbidden"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
			endpoint, massd, factory := startRecoveryMASS(t, t.TempDir(), "", &spec)
			peer.mass = massd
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
			} else {
				factory.markMissing(t, massd, old)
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
					map[string]any{"action": "prompt", "text": "Continue editing", "target": chatFixtureTarget(old)})
				require.Equal(t, http.StatusOK, status, string(data))
				select {
				case chat := <-submitted:
					require.Equal(t, "turn/start", chat.method)
					require.Equal(t, peer.nativeID(t, old.SessionID), chat.session)
					require.Equal(t, "Continue editing", chat.text)
				default:
					t.Fatal("chat returned before the native submission")
				}
			}
			var closed rpcwire.SessionV7
			require.NoError(t, rpcfixture.SaveResult(&closed)(massd.CloseSessionV7(t.Context(), resource.SessionRef{Namespace: old.Namespace, Name: old.Name}, nil)))
			update := updateReminderWork(t, issue, work)
			require.Eventually(t, func() bool { return calls.Load() >= 1 }, 6*time.Second, 25*time.Millisecond)
			require.Len(t, ticketBindings(t, p), 1)
			if scenario != "temporary" {
				require.Eventually(t, func() bool {
					current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+old.ID)
					return current.State == "pending" && strings.Contains(current.LastError, "operator_review_required") && current.NextAttemptAt != ""
				}, 18*time.Second, 100*time.Millisecond)
				if scenario == "writer_unconfirmed" {
					require.EqualValues(t, 1, calls.Load(), "known missing material requires rechecking isolation, not repeating Resume")
				} else {
					require.Greater(t, calls.Load(), int32(1))
				}
				require.Len(t, ticketBindings(t, p), 1)
				corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "pending")
				require.EqualValues(t, 3, peer.threadIDs.Load())
				peer.quiet(t, 250*time.Millisecond)
				return
			}
			call := peer.next(t, "turn/start")
			decodeInternalBatch(t, call, update.NotificationEventID)
			require.Equal(t, peer.nativeID(t, old.SessionID), call.session)
			require.Len(t, ticketBindings(t, p), 1)
			call.accept()
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
		})
	}
}

func TestLifecycleNativeCancelReopenAndReplace(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, operatorFile := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	issueBinding, source := nativeWorkIssue(t, f, p, peer, router, "lifecycle-issue")
	issue := startRoleMCP(t, f, issueBinding)
	ticket := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "lifecycle-ticket")).Ticket
	dependent := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "lifecycle-dependency")).Ticket
	dependent = block(t, issue, dependent, "set-dependency", "Waiting for input")
	dependentBinding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+dependent.CurrentSessionBindingID)
	require.Equal(t, dependent.ID, dependentBinding.OwnerID)
	require.Equal(t, 1, dependentBinding.Generation)
	require.Equal(t, "unassigned", dependentBinding.State)
	require.Empty(t, dependentBinding.SessionUID)
	require.False(t, dependentBinding.PreparationStarted)
	completed := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "existing-result")).Ticket
	completedBindingID := completed.CurrentSessionBindingID
	completed = mcpWork[ticketpkg.WorkReceipt](t, issue, "complete_ticket", ticketpkg.TicketRequest{OperationID: "accept-existing", TicketID: completed.ID, ExpectedRevision: completed.Revision, Content: corefixture.WorkContent("Done"), Refs: corefixture.MessageRefs(source.MessageID)}).Ticket
	retiredBeforeStart := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+completedBindingID)
	require.Equal(t, completed.ID, retiredBeforeStart.OwnerID)
	require.Equal(t, "unassigned_terminal", retiredBeforeStart.RetiredReason)
	require.Empty(t, retiredBeforeStart.SessionUID)

	start := corefixture.StartRequest("first-start", ticket)
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", start)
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
	require.Equal(t, peer.nativeID(t, ticketBinding.SessionID), inFlight.session)
	decodeInternalBatch(t, inFlight, x.StartEventID)
	cancel := corefixture.TicketLifecycle("cancel-in-flight", work.Ticket)
	canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", cancel)
	require.Equal(t, canceled, mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", cancel))
	require.Equal(t, "canceled", canceled.Ticket.Status)
	require.Equal(t, x.ID, canceled.Ticket.CurrentSessionBindingID)
	require.Equal(t, "requested", canceled.SessionBinding.Stop.Status)
	reopen := reopenRequest("open-ticket", canceled.Ticket)
	reopened := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", reopen)
	require.Equal(t, reopened, mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", reopen))
	require.Equal(t, "pending", reopened.Ticket.Status)
	require.Nil(t, reopened.SessionBinding)
	require.Equal(t, work, mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", start))
	nextStart := corefixture.StartRequest("second-start", reopened.Ticket)
	mcpWorkError(t, ticketMCP, "get_ticket", "stale_binding", struct{}{})
	ticketBindingIDs := func() []string {
		t.Helper()
		var ids []string
		for _, binding := range ticketBindings(t, p) {
			if binding.OwnerID == ticket.ID {
				ids = append(ids, binding.ID)
			}
		}
		return ids
	}
	require.Equal(t, []string{x.ID}, ticketBindingIDs())
	require.Equal(t, dependent, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+dependent.ID))
	inFlight.accept()
	require.Empty(t, corefixture.WaitWorkEvent(t, p, x.StartEventID, "superseded").SentAt)
	stop := corefixture.WaitObservedStop(t, p, "session-bindings", x.ID)
	require.Equal(t, "controlAcknowledged", stop.Receipt.Result)
	require.Equal(t, "idle", stop.Observation.State)

	examination := inspectRoleBinding(t, p, operatorFile, ticketBinding.ID)
	require.Equal(t, ticketBinding.SessionID, examination.SessionBinding.SessionID)
	require.Equal(t, "dormant", examination.SessionBinding.State)
	require.Equal(t, stop.Status, examination.SessionBinding.Stop.Status)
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
	var viaResource coreserver.SessionBindingInspection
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
	var replay sessionpkg.Recovery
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
	var previous rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&previous)(massd.GetSessionV7(t.Context(), resource.SessionRef{Namespace: ticketBinding.Namespace, Name: ticketBinding.Name})))
	require.Equal(t, "offline", string(previous.Status.State))

	nextStart.ExpectedRevision = corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID).Revision
	nextStart.Content = corefixture.WorkContent("Verify the replacement build")
	next := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", nextStart)
	nextBinding := corefixture.WaitBinding(t, p, "ticket", next.SessionBinding.ID, "ready")
	require.Equal(t, x.Generation+1, next.SessionBinding.Generation)
	require.NotEqual(t, ticketBinding.SessionID, nextBinding.SessionID)
	nextInput := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, nextBinding.SessionID), nextInput.session)
	require.Equal(t, "ticket_session_started", decodeInternalBatch(t, nextInput, next.SessionBinding.StartEventID)[0].Kind)
	current := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, corefixture.RoleToken(t, f, nextBinding), "get_ticket", struct{}{})
	require.Equal(t, next.SessionBinding.ID, current.Ticket.CurrentSessionBindingID)
	require.Contains(t, nextInput.text, "Verify the replacement build")
	nextInput.accept()
	corefixture.WaitWorkEvent(t, p, next.SessionBinding.StartEventID, "sent")
	dispatches, _ := conversationPage(t, p, url.Values{
		"issueId": {issueBinding.OwnerID}, "filter": {"ticket_session_dispatch"},
	})
	require.Len(t, dispatches, 2)
	for i, binding := range []struct{ id, start string }{{next.SessionBinding.ID, next.SessionBinding.StartEventID}, {x.ID, x.StartEventID}} {
		require.Equal(t, "ticket_session_dispatch/"+binding.start, dispatches[i].ID)
		require.Equal(t, "ticket_session_started", dispatches[i].DispatchKind)
		require.Equal(t, ticket.ID, dispatches[i].TicketID)
		require.Equal(t, binding.id, dispatches[i].SessionBindingID)
	}
	mcpWorkError(t, ticketMCP, "get_ticket", "stale_binding", struct{}{})
	for tool, args := range map[string]any{
		"reply_issue":          ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("Stale")},
		"get_internal_event":   map[string]string{"event_id": x.StartEventID},
		"list_internal_events": map[string]string{"issueId": issueBinding.OwnerID},
		"get_trigger_message":  map[string]string{"messageId": source.MessageID},
	} {
		status, data = corefixture.RequestMCPTool(t, p.Endpoint, tool, ticketToken, args)
		errorCode(t, status, data, http.StatusConflict, "stale_binding")
	}
	mcpWorkError(t, ticketMCP, "reply_issue", "stale_binding", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("late")})
	require.Equal(t, next.SessionBinding.ID, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID).CurrentSessionBindingID)
	corefixture.WaitWorkEvent(t, p, next.SessionBinding.StartEventID, "sent")
	nextInput.end("turn-" + nextInput.session)
	ended := waitReminder(t, p, next.SessionBinding)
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
	sleepingTask := mcpWork[scheduledtask.ScheduledTask](t, issue, "create_scheduled_task", corefixture.ScheduledTaskInput("before-issue-cancel", corefixture.ScheduledTaskLater))
	issueCancel := corefixture.CancelIssue("cancel-issue", 1)
	oldIssue := mcpWork[issuepkg.Issue](t, issue, "cancel_issue", issueCancel)
	mcpWorkError(t, issue, "cancel_issue", "stale_binding", issueCancel)
	require.Equal(t, "canceled", oldIssue.Status)
	require.Equal(t, "canceled", corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID).Status)
	require.Equal(t, "canceled", corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+dependent.ID).Status)
	require.Equal(t, completed, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+completed.ID))
	mcpWorkError(t, issue, "reopen_issue", "stale_binding", corefixture.ReopenIssue("use-old-issue", oldIssue.Revision))
	require.Equal(t, "observed", corefixture.WaitObservedStop(t, p, "session-bindings", issueBinding.ID).Status)
	require.Equal(t, "observed", corefixture.WaitObservedStop(t, p, "session-bindings", next.SessionBinding.ID).Status)
	follow := corefixture.TriggerInput("after-issue-cancel")
	follow.Message.ThreadID, follow.ReplyTarget = corefixture.FixtureThreadID("lifecycle-issue"), nil
	queued := corefixture.SubmitTriggerInput(t, p, f, follow)
	scheduled := triggerOwnedTask(t, p, operatorFile, sleepingTask.ID)
	require.Equal(t, "pending", corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+scheduled.EventID).Status)
	require.Equal(t, "pending", corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+queued.EventID).Status)
	peer.quiet(t, 250*time.Millisecond)
	issueRecovery := corefixture.RecoveryFor("restore-issue", "replace", issueBinding.ID)
	issueRecovery.StopRuntime = true
	restored := corefixture.RecoverRoleBinding(t, p, operatorFile, issueRecovery)
	require.Len(t, restored.RelatedReleases, 1)
	require.Equal(t, nextBinding.ID, restored.RelatedReleases[0].SessionBindingID)
	retiredBinding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+nextBinding.ID)
	require.Equal(t, "runtime_stopped", retiredBinding.Close.Method)
	newIssue := corefixture.WaitBinding(t, p, "issue", oldIssue.ID, "ready")
	require.Equal(t, restored.ReplacementSessionBindingID, newIssue.ID)
	require.Equal(t, issueBinding.Generation+1, newIssue.Generation)
	require.NotEqual(t, issueBinding.SessionID, newIssue.SessionID)
	var foundFollowup, foundRecovery, foundScheduled bool
	for range 4 {
		call := peer.next(t, "")
		require.Equal(t, peer.nativeID(t, newIssue.SessionID), call.session)
		for _, internalEvent := range decodeInternalBatch(t, call) {
			if internalEvent.ID == scheduled.EventID {
				require.Equal(t, "routed_message", internalEvent.Kind)
				foundScheduled = true
			}
			if internalEvent.ID == queued.EventID {
				require.Equal(t, "routed_message", internalEvent.Kind)
				foundFollowup = true
			}
		}
		require.NotContains(t, call.text, "previousSessionBindingId")
		require.NotContains(t, call.text, "internal_info")
		foundRecovery = foundRecovery || strings.Contains(call.text, "binding_recovered")
		call.answer <- nativeSubmitAnswer{complete: true}
		if foundFollowup && foundRecovery && foundScheduled {
			break
		}
	}
	require.True(t, foundScheduled)
	require.True(t, foundFollowup)
	require.True(t, foundRecovery)
	corefixture.WaitRouteStatus(t, p, scheduled.EventID, "sent")
	corefixture.WaitRouteStatus(t, p, queued.EventID, "sent")
	require.Equal(t, "canceled", corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+oldIssue.ID).Status)
	newOwner := startRoleMCP(t, f, newIssue)
	mcpWorkError(t, issue, "update_issue_block", "stale_binding", issueBlockArgs("late", oldIssue.Revision, nil))
	for _, reason := range []any{nil, corefixture.MarkdownReply("Waiting")} {
		mcpWorkError(t, newOwner, "update_issue_block", "failed_precondition", issueBlockArgs("late", oldIssue.Revision, reason))
	}
	reopenedIssue := mcpWork[issuepkg.Issue](t, newOwner, "reopen_issue", corefixture.ReopenIssue("reopen-issue", oldIssue.Revision))
	require.Equal(t, "active", reopenedIssue.Status)
	require.Equal(t, oldIssue.Revision+1, reopenedIssue.Revision)
	require.Equal(t, []scheduledtask.ScheduledTask{sleepingTask}, listIssueScheduledTasks(t, newOwner))
	require.Equal(t, "canceled", corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID).Status)
	require.ElementsMatch(t, []string{x.ID, nextBinding.ID}, ticketBindingIDs())
	mcpWorkError(t, issue, "create_ticket", "stale_binding", corefixture.TicketInput(f.Dir, "old-delayed-command"))
	oldTicket := corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID)
	openedTicket := mcpWork[ticketpkg.WorkReceipt](t, newOwner, "reopen_ticket", reopenRequest("reopen-after-issue", oldTicket))
	third := mcpWork[ticketpkg.WorkReceipt](t, newOwner, "send_to_ticket", corefixture.StartRequest("start-after-issue", openedTicket.Ticket))
	require.Equal(t, next.SessionBinding.ID, third.SessionBinding.ID)
	thirdBinding := corefixture.WaitBinding(t, p, "ticket", third.SessionBinding.ID, "ready")
	thirdInput := peer.next(t, "turn/start")
	thirdInput.accept()
	require.Equal(t, peer.nativeID(t, thirdBinding.SessionID), thirdInput.session)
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
	t.Parallel()
	for _, archived := range []bool{false, true} {
		t.Run(fmt.Sprintf("archived=%t", archived), func(t *testing.T) {
			testClaudeRouterMissingProject(t, archived)
		})
	}
}

func testClaudeRouterMissingProject(t *testing.T, archived bool) {
	endpoint, c, native, _, workspace, project := startClaudeBindingPeer(t)
	f, _ := routerClaudeFixture(t, endpoint, workspace)
	p := f.Start()
	original := corefixture.WaitBinding(t, p, "router", "", "ready")
	handled := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("claude-router-already-handled"))
	defer logClaudeFixtureRouteFailure(t, f.Data, native, handled.EventID)
	sent := corefixture.WaitRouteStatus(t, p, handled.EventID, "sent")
	request := routing.RouteRequest{
		OperationID: "claude-router-already-handled", Reason: "Already handled",
		MessageIDs: []string{handled.MessageID}, RequestEventIDs: map[string]string{handled.MessageID: handled.EventID},
	}
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, original), request)
	require.NotEmpty(t, decision.ID)
	handledRecord := corefixture.ReadRecord[map[string]any](t, p, "trigger-messages/"+handled.MessageID)
	require.Equal(t, "ignored", handledRecord["routing"].(map[string]any)["state"])
	originalTranscript := filepath.Join(project, massNativeID(t, c, original.SessionID)+".jsonl")
	require.Eventually(t, func() bool {
		_, err := os.Stat(originalTranscript)
		return err == nil
	}, 5*time.Second, 25*time.Millisecond)
	stopRouterRuntime(t, c, original)
	ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
	if archived {
		require.NoError(t, rpcfixture.DiscardResult(c.ArchiveSessionV7(t.Context(), ref, false)))
	}
	require.NoError(t, os.Remove(originalTranscript))

	message := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("claude-router-recovery"))
	require.Eventually(t, func() bool {
		return corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID).State == "revoked"
	}, 10*time.Second, 25*time.Millisecond)
	replacement := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, original.Generation+1, replacement.Generation)
	require.Equal(t, original.ID, replacement.PreviousSessionBindingID)
	require.NotEqual(t, original.SessionID, replacement.SessionID)
	require.NotEqual(t, original.Namespace+"/"+original.Name, replacement.Namespace+"/"+replacement.Name)
	var oldSession rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&oldSession)(c.GetSessionV7(t.Context(), ref)))
	require.Equal(t, "offline", string(oldSession.Status.State))
	require.Equal(t, resource.SessionReasonRecoveryMissing, oldSession.Status.Reason)
	require.Equal(t, archived, oldSession.Spec.Archived)
	retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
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
	require.Equal(t, replacement.Namespace+"/"+replacement.Name, reopened.Namespace+"/"+reopened.Name)
	require.Len(t, corefixture.Bindings(t, p), 2)
	require.Equal(t, "revoked", corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID).State)
	require.Equal(t, handledRecord, corefixture.ReadRecord[map[string]any](t, p, "trigger-messages/"+handled.MessageID))
	require.Equal(t, waitingRecord, corefixture.ReadRecord[map[string]any](t, p, "trigger-messages/"+message.MessageID))
	require.Equal(t, sent, corefixture.WaitRouteStatus(t, p, handled.EventID, "sent"))
	require.Equal(t, continued, corefixture.WaitRouteStatus(t, p, message.EventID, "sent"))
	require.Equal(t, []string{massNativeID(t, c, original.SessionID)}, routerEventSessions(t, native, handled.EventID))
	require.Equal(t, []string{massNativeID(t, c, replacement.SessionID)}, routerEventSessions(t, native, message.EventID))
}

func TestBindingClaudeReusesClosedSessionWithStableMCP(t *testing.T) {
	t.Parallel()
	endpoint, c, native, _, workspace, project := startClaudeBindingPeer(t)
	require.NoError(t, os.MkdirAll(project, 0o700))
	f, operatorFile := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("claude-reuse"))
	defer logClaudeFixtureRouteFailure(t, f.Data, native, source.EventID)
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	decision := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", corefixture.NewRoute("claude-reuse", workspace, source))
	issueBinding := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	issue := startRoleMCP(t, f, issueBinding)
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", decision.Targets[0].IssueID)
	create := corefixture.TicketInput(workspace, "claude-ticket")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	old := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	oldProcess := startRoleMCP(t, f, old)
	oldCredential := corefixture.RoleToken(t, f, old)
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	observed := waitReminder(t, p, work.SessionBinding)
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
	nativePID, firstSubmission := nativeInput(massNativeID(t, c, old.SessionID), old.StartEventID)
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
					Binding         struct{ ID, Role string }
				}
				if json.Unmarshal([]byte(line), &row) == nil && row.Binding.ID == want.id && row.Tool == want.tool {
					require.Equal(t, "/apis/mcp/"+row.Binding.Role, row.MCPPath)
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
	canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("claude-cancel", work.Ticket))
	_ = corefixture.WaitObservedStop(t, p, "session-bindings", work.SessionBinding.ID)
	req := corefixture.RecoveryFor("close-claude-session", "settle", old.ID)
	closed := corefixture.RecoverRoleBinding(t, p, operatorFile, req)
	require.Equal(t, "native_session_closed", closed.Close.Method)
	require.True(t, closed.Close.Reusable)
	require.ErrorIs(t, syscall.Kill(nativePID, 0), syscall.ESRCH)
	require.True(t, findMCP("released"))
	var released rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&released)(c.GetSessionV7(t.Context(), resource.SessionRef{Namespace: old.Namespace, Name: old.Name})))
	require.Equal(t, "offline", string(released.Status.State))
	reopened := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", reopenRequest("claude-reopen", canceled.Ticket))
	gate := filepath.Join(native, "hold-result-"+massNativeID(t, c, old.SessionID))
	require.NoError(t, os.WriteFile(gate, nil, 0o600))
	releaseResult := func() { require.NoError(t, os.WriteFile(gate+".released", nil, 0o600)) }
	defer releaseResult()
	next := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", corefixture.StartRequest("claude-resume", reopened.Ticket))
	require.Equal(t, work.Ticket.ID, work.SessionBinding.OwnerID)
	require.Equal(t, 1, work.SessionBinding.Generation)
	require.Equal(t, work.Ticket.ID, next.SessionBinding.OwnerID)
	require.Equal(t, 1, next.SessionBinding.Generation)
	replayed := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	require.Equal(t, work.Ticket.ID, replayed.Ticket.ID)
	require.Equal(t, work, replayed)
	require.Equal(t, work.SessionBinding.ID, replayed.SessionBinding.ID)
	fresh := corefixture.WaitBinding(t, p, "ticket", next.SessionBinding.ID, "ready")
	require.Equal(t, old.SessionID, fresh.SessionID)
	require.Equal(t, old.Namespace+"/"+old.Name, fresh.Namespace+"/"+fresh.Name)
	require.False(t, fresh.HandoffPending)
	require.Equal(t, old.Generation, fresh.Generation)
	require.Contains(t, readTrace(), `"method":"full_access","params":{"resumed":false,"sessionId":"`+massNativeID(t, c, old.SessionID)+`"}`)
	require.Contains(t, readTrace(), `"method":"full_access","params":{"resumed":true,"sessionId":"`+massNativeID(t, c, old.SessionID)+`"}`)
	require.Equal(t, oldCredential, corefixture.RoleToken(t, f, fresh))
	require.Eventually(t, func() bool {
		var original string
		for _, row := range readClaudeOpens(native) {
			if row.Binding.ID != fresh.ID || row.Tool != "get_ticket" {
				continue
			}
			if row.NativePID == nativePID {
				original = row.CredentialSHA256
			} else if row.Resumed && original != "" && row.CredentialSHA256 == original {
				return true
			}
		}
		return false
	}, 5*time.Second, 25*time.Millisecond, "resumed native client must authenticate as the same binding")
	corefixture.WaitWorkEvent(t, p, fresh.StartEventID, "sent")
	waitState := func(state string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var session rpcwire.SessionV7
			return rpcfixture.SaveResult(&session)(c.GetSessionV7(t.Context(), resource.SessionRef{Namespace: fresh.Namespace, Name: fresh.Name})) == nil && string(session.Status.State) == state
		}, 5*time.Second, 20*time.Millisecond)
	}
	waitState("running")
	current := startRoleMCP(t, f, fresh)
	require.Equal(t, next.SessionBinding.ID, mcpWork[ticketpkg.WorkReceipt](t, current, "get_ticket", struct{}{}).Ticket.CurrentSessionBindingID)
	require.Equal(t, fresh.ID, mcpWork[ticketpkg.WorkReceipt](t, oldProcess, "get_ticket", struct{}{}).Ticket.CurrentSessionBindingID)
	replyReq := ticketpkg.ReplyIssueRequest{OperationID: "reply", Content: corefixture.MarkdownReply("Done")}

	reply := mcpWork[ticketpkg.ReplyReceipt](t, current, "reply_issue", replyReq)
	require.Equal(t, reply, mcpWork[ticketpkg.ReplyReceipt](t, current, "reply_issue", replyReq))
	releaseResult()
	waitState("idle")
	resumed := corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+fresh.ID)
	require.Equal(t, "reply_received", resumed.ReminderEligibility)
	require.False(t, resumed.ReminderScheduled)
	require.Empty(t, resumed.ReminderEventID)
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	require.Equal(t, old.ID, fresh.ID)
	require.NotEqual(t, old.StartEventID, fresh.StartEventID)
	_, resumedSubmission := nativeInput(massNativeID(t, c, fresh.SessionID), fresh.StartEventID)
	require.NotEqual(t, firstSubmission, resumedSubmission)
	mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel-resumed", next.Ticket))
	corefixture.WaitObservedStop(t, p, "session-bindings", next.SessionBinding.ID)
	settled := corefixture.RecoverRoleBinding(t, p, operatorFile, corefixture.RecoveryFor("settle-resumed", "settle", fresh.ID))
	require.True(t, settled.Close.Reusable)
	reviewRequest := corefixture.TicketInput(workspace, "review")
	reviewRequest.Template = "review"
	reviewRequest.Content = corefixture.WorkContent("Review")
	review := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", reviewRequest)
	reviewBinding := corefixture.WaitBinding(t, p, "ticket", review.SessionBinding.ID, "ready")
	require.NotEqual(t, fresh.SessionID, reviewBinding.SessionID)
	require.NotEqual(t, fresh.Namespace+"/"+fresh.Name, reviewBinding.Namespace+"/"+reviewBinding.Name)
	require.False(t, reviewBinding.HandoffPending)
	require.Equal(t, corefixture.ReviewModel, bindingProfile(reviewBinding))
	var reviewSession rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&reviewSession)(c.GetSessionV7(t.Context(), resource.SessionRef{Namespace: reviewBinding.Namespace, Name: reviewBinding.Name})))
	require.Equal(t, &runtime.InitialSessionConfig{Model: corefixture.ReviewModel.Model, PermissionPreset: agent.PermissionPresetFullAccess}, reviewSession.Spec.Config)
	require.Equal(t, &runtime.ToolOptions{Elicitation: new(false)}, reviewSession.Spec.Tools)
	require.Equal(t, &rpcwire.SessionToolsV7{}, reviewSession.Status.EffectiveTools)
	historical := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+next.SessionBinding.ID)
	require.Equal(t, fresh.SessionID, historical.SessionID)
	require.Equal(t, corefixture.TicketModel, bindingProfile(historical))
	t.Logf("Claude native PID %d exited before offline readback. Matching parameters resumed the same Session with the same HTTP MCP token, and a new profile created a separate Session.", nativePID)

	reviewStart := corefixture.WaitWorkEvent(t, p, review.SessionBinding.StartEventID, "sent")
	reviewRef := resource.SessionRef{Namespace: reviewBinding.Namespace, Name: reviewBinding.Name}
	require.NoError(t, rpcfixture.SaveResult(&released)(c.CloseSessionV7(t.Context(), reviewRef, nil)))
	require.Equal(t, resource.SessionReasonOwnerReleased, released.Status.Reason)
	reviewUpdate := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", ticketpkg.TicketRequest{
		OperationID: "claude-normal-resume", TicketID: review.Ticket.ID, ExpectedRevision: review.Ticket.Revision,
		Content: corefixture.WorkContent("Continue reviewing after closing the Session."),
	})
	corefixture.WaitWorkEvent(t, p, reviewUpdate.NotificationEventID, "sent")
	reattached := corefixture.WaitBinding(t, p, "ticket", review.SessionBinding.ID, "ready")
	require.Equal(t, reviewBinding.SessionID, reattached.SessionID)
	require.Equal(t, reviewBinding.Namespace+"/"+reviewBinding.Name, reattached.Namespace+"/"+reattached.Name)
	require.Contains(t, readTrace(), `"method":"full_access","params":{"resumed":true,"sessionId":"`+massNativeID(t, c, reattached.SessionID)+`"}`)
	require.Equal(t, reviewStart, corefixture.WaitWorkEvent(t, p, review.SessionBinding.StartEventID, "sent"))

	require.NoError(t, rpcfixture.SaveResult(&released)(c.CloseSessionV7(t.Context(), reviewRef, nil)))
	require.NoError(t, rpcfixture.SaveResult(&released)(c.ArchiveSessionV7(t.Context(), reviewRef, false)))
	require.True(t, released.Spec.Archived)
	require.NoError(t, os.Remove(filepath.Join(project, massNativeID(t, c, reviewBinding.SessionID)+".jsonl")))
	// MASS keeps the archived bit when it confirms missing recovery material.
	require.Error(t, rpcfixture.DiscardResult(c.ResumeSessionV7(t.Context(), reviewRef, resource.SessionResumeV7{})))
	require.NoError(t, rpcfixture.SaveResult(&released)(c.GetSessionV7(t.Context(), reviewRef)))
	require.True(t, released.Spec.Archived)
	require.Equal(t, resource.SessionReasonRecoveryMissing, released.Status.Reason)
	lostReview := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", ticketpkg.TicketRequest{
		OperationID: "claude-replace-missing-transcript", TicketID: review.Ticket.ID, ExpectedRevision: reviewUpdate.Ticket.Revision,
		Content: corefixture.WorkContent("Continue the review with the latest goal."),
	})
	retired := corefixture.WaitBinding(t, p, "ticket", reattached.ID, "revoked")
	require.NotNil(t, retired.Recovery)
	require.False(t, retired.PreviousOwnerUnknown)
	replacement := corefixture.WaitBinding(t, p, "ticket", retired.Recovery.ReplacementSessionBindingID, "ready")
	require.NotEqual(t, reattached.SessionID, replacement.SessionID)
	require.NotEqual(t, reattached.Namespace+"/"+reattached.Name, replacement.Namespace+"/"+replacement.Name)
	corefixture.WaitWorkEvent(t, p, lostReview.NotificationEventID, "sent")
	require.NoError(t, rpcfixture.SaveResult(&released)(c.GetSessionV7(t.Context(), reviewRef)))
	require.Equal(t, resource.SessionReasonRecoveryMissing, released.Status.Reason)
}

func TestIssueLifecycleCancelRollsBackTicketStopsAndEvents(t *testing.T) {
	t.Parallel()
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
	original := mcpWork[issuepkg.Issue](t, issue, "get_issue", struct{}{})
	if status == "blocked" {
		original = mcpWork[issuepkg.Issue](t, issue, "update_issue_block", issueBlockArgs("wait", original.Revision, corefixture.MarkdownReply("Await approval")))
	}
	require.Equal(t, status, original.Status)
	create := corefixture.TicketInput(f.Dir, "cancel-active")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	started := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	corefixture.WaitWorkEvent(t, p, started.SessionBinding.StartEventID, "sent")
	ticket := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "ticket", started.SessionBinding.ID, "ready"))
	reply := mcpWork[ticketpkg.ReplyReceipt](t, ticket, "reply_issue", ticketpkg.ReplyIssueRequest{OperationID: "progress", Content: corefixture.MarkdownReply("Checks passed")})
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
	active := mcpWork[ticketpkg.Ticket](t, issue, "get_ticket", map[string]string{"ticketId": started.Ticket.ID})
	require.Equal(t, original, mcpWork[issuepkg.Issue](t, issue, "get_issue", struct{}{}))
	dependent := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "cancel-dependent")).Ticket
	dependent = block(t, issue, dependent, "block-on-active", "Waiting for input")
	pending := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "cancel-pending")).Ticket
	var unassigned []sessionpkg.SessionBinding
	for _, item := range []ticketpkg.Ticket{dependent, pending} {
		require.NotEmpty(t, item.CurrentSessionBindingID)
		before := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+item.CurrentSessionBindingID)
		require.Equal(t, item.ID, before.OwnerID)
		require.Equal(t, "unassigned", before.State)
		require.Empty(t, before.SessionUID)
		require.Nil(t, before.Stop)
		unassigned = append(unassigned, before)
	}
	mcpWorkError(t, issue, "complete_issue", "not_found", corefixture.CompleteIssue("unfinished", original.Revision, "notes.txt"))

	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	// Fail on the third cancellation event, after all three Ticket updates.
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_cancel BEFORE INSERT ON internal_events
 WHEN NEW.kind='ticket_canceled' AND (SELECT COUNT(*) FROM internal_events WHERE kind='ticket_canceled')=2
 BEGIN SELECT RAISE(ABORT,'cancel'); END`)
	require.NoError(t, err)
	cancel := corefixture.CancelIssue("cancel-issue-at-once", original.Revision)
	mcpWorkError(t, issue, "cancel_issue", "unavailable", cancel)
	_, err = db.ExecContext(t.Context(), "DROP TRIGGER reject_cancel")
	require.NoError(t, err)
	require.Equal(t, original, mcpWork[issuepkg.Issue](t, issue, "get_issue", struct{}{}))
	for _, before := range []ticketpkg.Ticket{active, dependent, pending} {
		require.Equal(t, before, mcpWork[ticketpkg.Ticket](t, issue, "get_ticket", map[string]string{"ticketId": before.ID}))
	}
	for _, id := range []string{binding.ID, started.SessionBinding.ID} {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+id)
		require.NotEqual(t, "revoked", current.State)
		require.Nil(t, current.Stop)
	}
	for _, before := range unassigned {
		require.Equal(t, before, corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+before.ID))
	}
	require.Empty(t, internalRows(t, f, "kind IN ('ticket_canceled','issue_canceled')"))

	canceled := mcpWork[issuepkg.Issue](t, issue, "cancel_issue", cancel)
	require.Equal(t, "canceled", canceled.Status)
	require.Equal(t, cancel["content"], *canceled.StatusContent)
	for _, before := range []ticketpkg.Ticket{active, dependent, pending} {
		after := corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+before.ID)
		require.Equal(t, "canceled", after.Status)
		require.Equal(t, before.Revision+1, after.Revision)
		require.Equal(t, canceled.StatusContent, after.StatusContent)
		if before.ID == active.ID {
			require.Equal(t, started.SessionBinding.ID, after.CurrentSessionBindingID)
		} else {
			require.Empty(t, after.CurrentSessionBindingID)
		}
	}
	for _, before := range unassigned {
		retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+before.ID)
		require.Equal(t, before.ID, retired.ID)
		require.Equal(t, before.OwnerID, retired.OwnerID)
		require.Equal(t, before.Generation, retired.Generation)
		require.Equal(t, "revoked", retired.State)
		require.NotEmpty(t, retired.RetiredAt)
		require.Equal(t, "unassigned_terminal", retired.RetiredReason)
		require.Empty(t, retired.SessionUID)
		require.Nil(t, retired.Stop)
	}
	for _, id := range []string{binding.ID, started.SessionBinding.ID} {
		retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+id)
		require.Equal(t, "dormant", retired.State)
		require.NotNil(t, retired.Stop)
		require.NotEmpty(t, retired.Stop.RequestedAt)
	}
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_canceled"), 3)
	p.Stop(t, false)
	p = f.Start()
	code, body := corefixture.RequestMCPTool(t, p.Endpoint, "cancel_issue", token, cancel)
	errorCode(t, code, body, http.StatusConflict, "stale_binding")
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_canceled"), 3)
	require.Equal(t, canceled, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+binding.OwnerID))
}
