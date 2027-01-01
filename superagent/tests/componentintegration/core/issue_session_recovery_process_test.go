package core_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type coldPromptDelivery struct {
	transport.API
	sessionKey   atomic.Pointer[string]
	snapshot     events.SessionState
	prompts      atomic.Int32
	resumes      atomic.Int32
	resumeNeeded atomic.Int32
	reject       string
}

func (api *coldPromptDelivery) targeted(ref resource.SessionRef) bool {
	key := api.sessionKey.Load()
	return key != nil && ref.Namespace+"/"+ref.Name == *key
}

func (api *coldPromptDelivery) GetSession(ref resource.SessionRef) (resource.Session, error) {
	found, err := api.API.GetSession(ref)
	if err == nil && api.targeted(ref) && found.Status.State == "offline" {
		found.Status.State, found.Status.Reason = api.snapshot, ""
		found.Status.AppliedGeneration = found.Metadata.Generation
	}
	return found, err
}

func (api *coldPromptDelivery) SendPromptV7(ctx context.Context, ref resource.SessionRef, input runtime.Input, expected *resource.SessionPromptPrecondition) (runtime.InputReceipt, error) {
	if api.targeted(ref) {
		api.prompts.Add(1)
		if api.reject == "generic-conflict" {
			return runtime.InputReceipt{}, &runtime.OperationError{Code: "conflict", Reason: "fixture_conflict"}
		}
	}
	receipt, err := api.API.SendPromptV7(ctx, ref, input, expected)
	if op, ok := errors.AsType[*runtime.OperationError](err); ok && api.targeted(ref) && op.Reason == "session_resume_required" {
		api.resumeNeeded.Add(1)
	}
	return receipt, err
}

func (api *coldPromptDelivery) ResumeSessionV7(ctx context.Context, ref resource.SessionRef, options resource.SessionResumeV7) (resource.Session, error) {
	if api.targeted(ref) {
		attempt := api.resumes.Add(1)
		if api.reject == "capacity" && attempt == 1 {
			return resource.Session{}, &runtime.OperationError{Code: "conflict", Reason: runtime.ResumeReasonCapacity}
		}
	}
	return api.API.ResumeSessionV7(ctx, ref, options)
}

func TestIssueEvent1740ResumesAfterUnknownPromptRejection(t *testing.T) {
	for _, scenario := range []string{"delivered", "capacity", "generic-conflict"} {
		t.Run(scenario, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			boundary.Driver.AllowResume = true
			api := &coldPromptDelivery{API: boundary.Svc, snapshot: events.Unknown, reject: scenario}
			fixture := ticketResumeFixture(t, api)
			process := fixture.Start()
			original, _ := workBoundaryIssue(t, fixture, process)
			_, err := boundary.Svc.StopRuntime(t.Context(), original.RuntimeRef)
			require.NoError(t, err)
			key := original.Namespace + "/" + original.Name
			api.sessionKey.Store(&key)
			db := issueRecoveryDB(t, fixture)
			const eventID = "evt-1740"
			t.Cleanup(func() {
				if t.Failed() {
					var status string
					_ = db.QueryRowContext(context.WithoutCancel(t.Context()), `SELECT delivery_status FROM internal_events WHERE event_id=?`, eventID).Scan(&status)
					t.Logf("event status=%s prompt calls=%d resume-required replies=%d resume calls=%d", status, api.prompts.Load(), api.resumeNeeded.Load(), api.resumes.Load())
				}
			})
			_, err = db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs)
 SELECT ?,kind,sender_kind,sender_id,receiver_kind,receiver_id,?,1,'pending',content,refs
 FROM internal_events WHERE receiver_kind='issue' AND receiver_id=? AND delivery_status='sent' ORDER BY seq LIMIT 1`,
				eventID, model.Now(), original.OwnerID)
			require.NoError(t, err)
			want := int32(1)
			if scenario == "generic-conflict" {
				waitInternalEvent(t, fixture, eventID, "dispatching")
				require.Eventually(t, func() bool {
					var reason string
					return db.QueryRowContext(t.Context(), `SELECT coalesce(attempts->>'$[0].errorReason','') FROM internal_events WHERE event_id=?`, eventID).Scan(&reason) == nil && reason == "fixture_conflict"
				}, 5*time.Second, 20*time.Millisecond)
				require.Zero(t, api.resumes.Load())
				require.Zero(t, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, original.SessionID), eventID))
			} else {
				waitInternalEvent(t, fixture, eventID, "sent")
				if scenario == "capacity" {
					want++
					var reason string
					require.NoError(t, db.QueryRowContext(t.Context(), `SELECT attempts->>'$[0].errorReason' FROM internal_events WHERE event_id=?`, eventID).Scan(&reason))
					require.Equal(t, runtime.ResumeReasonCapacity, reason)
				}
				ready := corefixture.WaitBinding(t, process, "issue", original.OwnerID, "ready")
				require.Equal(t, original.SessionID, ready.SessionID)
				require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
				require.Equal(t, want, api.resumeNeeded.Load())
				require.Equal(t, want, api.resumes.Load())
				require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, original.SessionID), eventID))
			}
			var attempts int32
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT json_array_length(attempts) FROM internal_events WHERE event_id=?`, eventID).Scan(&attempts))
			require.Equal(t, want, attempts)
			if scenario != "generic-conflict" {
				want++
			}
			require.Equal(t, want, api.prompts.Load())
		})
	}
}

func sendIssueRecoveryChat(t *testing.T, p *corefixture.Process, peer *nativeSubmitPeer, binding sessionpkg.SessionBinding, text, workID, history string) {
	t.Helper()
	chat := "/apis/core/v1/session-bindings/" + binding.ID + "/chat"
	done := make(chan int, 1)
	go func() {
		status, _ := corefixture.Request(t, http.MethodPost, p.Endpoint, chat, "", map[string]any{"action": "prompt", "text": text, "target": chatFixtureTarget(binding)})
		done <- status
	}()
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, binding.SessionID), call.session)
	require.Equal(t, text, call.text)
	call.answer <- nativeSubmitAnswer{workID: workID, complete: true, final: history}
	select {
	case status := <-done:
		require.Equal(t, http.StatusOK, status)
	case <-time.After(11 * time.Second):
		t.Fatal("chat prompt did not return")
	}
	requireBindingHistory(t, p, binding.ID, history)
}

func issueRecoveryDB(t *testing.T, f *corefixture.Fixture) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func closeReleasedIssueSession(t *testing.T, mass *client.Client, b sessionpkg.SessionBinding) {
	t.Helper()
	var released rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&released)(mass.CloseSessionV7(t.Context(), resource.SessionRef{Namespace: b.Namespace, Name: b.Name}, nil)))
	require.Equal(t, "offline", string(released.Status.State))
	require.Equal(t, resource.SessionReasonOwnerReleased, released.Status.Reason)
	require.Equal(t, b.Namespace+"/"+b.Name, released.Metadata.Namespace+"/"+released.Metadata.Name)
}

func routeNextIssueTask(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, issue sessionpkg.SessionBinding) {
	t.Helper()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("continue-after-recovery"))
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, router.SessionID), call.session)
	decodeInternalBatch(t, call, source.EventID)
	call.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	route := corefixture.NewRoute("continue-after-recovery", f.Dir, source)
	route.Targets[0].Create, route.Targets[0].IssueID = nil, issue.OwnerID
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), route)
	require.Equal(t, issue.OwnerID, decision.Targets[0].IssueID)
	next := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, issue.SessionID), next.session)
	next.answer <- nativeSubmitAnswer{complete: true}
	id := corefixture.WaitDelivered(t, p, source.MessageID, "issue", issue.OwnerID)
	decodeInternalBatch(t, next, id)
	peer.quiet(t, 300*time.Millisecond)
}

func TestIssueMissingMaterialDoesNotIsolateUnknownOwner(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	fixture, config, _, massData, _, stopMASS := nativeProcessFixture(t, peer)
	process := fixture.Start()
	routerBinding := corefixture.WaitBinding(t, process, "router", "", "ready")
	router := startRoleMCP(t, fixture, routerBinding)
	original, receipt := nativeWorkIssue(t, fixture, process, peer, router, "unknown-owner")
	prior := corefixture.WaitDelivered(t, process, receipt.MessageID, "issue", original.OwnerID)
	process.Stop(t, true)
	require.NoError(t, stopMASS(syscall.SIGTERM))

	massToken := strings.Repeat("E", 48)
	endpoint, mass, factory := startRecoveryMASS(t, massData, massToken, nil)
	require.NoError(t, rpcfixture.DiscardResult(mass.ResumeSessionV7(t.Context(), resource.SessionRef{Namespace: routerBinding.Namespace, Name: routerBinding.Name}, resource.SessionResumeV7{})))
	factory.markMissing(t, mass, original)
	db := issueRecoveryDB(t, fixture)
	const pending = "evt-wait-for-isolation"
	_, err := db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs)
 SELECT ?,kind,sender_kind,sender_id,receiver_kind,receiver_id,?,1,'pending',content,refs
 FROM internal_events WHERE event_id=?`, pending, model.Now(), prior)
	require.NoError(t, err)

	var closes atomic.Int32
	proxy := corefixture.ControlRPC(t, endpoint, nil, func(method string) {
		if method == "session/close" {
			closes.Add(1)
		}
	})
	tokenPath := fixture.SeedToken("massd-rebuild.token", massToken)
	corefixture.WriteFile(t, fixture.Config, config+fmt.Sprintf(
		"massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, tokenPath,
	))
	process = fixture.Start()
	require.Eventually(t, func() bool {
		binding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
		return strings.HasPrefix(binding.LastError, "session_writer_isolation_unconfirmed")
	}, 12*time.Second, 50*time.Millisecond)
	current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
	require.Nil(t, current.Close)
	require.Empty(t, current.RetiredAt)
	require.Equal(t, original.ID, corefixture.ReadRecord[issuepkg.Issue](t, process, "issues/"+original.OwnerID).SessionBindingID)
	require.Zero(t, closes.Load(), "a no-handle Close cannot rule out a surviving owner")
	waitInternalEvent(t, fixture, pending, "pending")
	process.Stop(t, false)
}

func TestIssueSessionOwnerRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, code, reason, classification string
	}{
		{"capacity", "conflict", runtime.ResumeReasonCapacity, "temporarily_unavailable"},
		{"runtime-unavailable", "conflict", runtime.ResumeReasonRuntimeUnavailable, "temporarily_unavailable"},
		{"conflicting-owner", "conflict", runtime.ResumeReasonOwnerConflict, "owner_conflict"},
		{"wrong-code", "internal", resource.SessionReasonRecoveryMissing, "failed"},
		{"rejected", "native_rejected", "resume_native_rejected", "failed"},
		{"unconfirmed", "outcome_unknown", "operation_unconfirmed", "outcome_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			f, config, operator, massData, _, stopMASS := nativeProcessFixture(t, peer)
			p := f.Start()
			router := corefixture.WaitBinding(t, p, "router", "", "ready")
			b, _ := nativeWorkIssue(t, f, p, peer, startRoleMCP(t, f, router), "retry-"+tc.name)
			const history = "Original Issue history before owner loss"
			sendIssueRecoveryChat(t, p, peer, b, "Keep this history", "before-loss", history)
			p.Stop(t, true)
			require.NoError(t, stopMASS(syscall.SIGTERM))
			endpoint, mass, token, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), massData)
			peer.mass = mass
			require.NoError(t, rpcfixture.DiscardResult(mass.ResumeSessionV7(t.Context(), resource.SessionRef{Namespace: router.Namespace, Name: router.Name}, resource.SessionResumeV7{})))
			var calls, closes atomic.Int32
			proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
				return tc.code, tc.reason, method == "session/resume" && calls.Add(1) == 1
			}, func(method string) {
				if method == "session/close" {
					closes.Add(1)
				}
			})
			path := f.SeedToken("massd-retry.token", token)
			corefixture.WriteFile(t, f.Config, config+fmt.Sprintf("massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, path))
			p = f.Start()
			var pending sessionpkg.SessionBinding
			require.Eventually(t, func() bool {
				pending = corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+b.ID)
				return pending.NextAttemptAt != "" && pending.Recovery != nil
			}, 6*time.Second, 25*time.Millisecond)
			require.Equal(t, "pending", pending.State)
			inspection := inspectRoleBinding(t, p, operator, b.ID)
			require.Equal(t, &sessionpkg.ResumeDiagnostic{Classification: tc.classification, Code: tc.code, Reason: tc.reason}, inspection.SessionBinding.Recovery.Resume)
			require.Equal(t, tc.classification, pending.Recovery.Resume.Classification)
			require.Empty(t, pending.Recovery.Resume.Reason)
			require.Empty(t, pending.Recovery.Resume.Code)
			require.EqualValues(t, 1, calls.Load())
			ready := corefixture.WaitBinding(t, p, "issue", b.OwnerID, "ready")
			require.Equal(t, b.ID, ready.ID)
			require.Equal(t, b.Namespace+"/"+b.Name, ready.Namespace+"/"+ready.Name)
			require.Equal(t, pending.Recovery.ID, ready.Recovery.ID)
			require.Equal(t, "completed", ready.Recovery.Status)
			require.EqualValues(t, 2, calls.Load())
			require.Zero(t, closes.Load())
			requireBindingHistory(t, p, b.ID, history)
			routeNextIssueTask(t, f, p, peer, ready)
		})
	}
}

func TestIssueSessionOwnerRecoveryRejectsPendingCredential(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, config, _, massData, _, stopMASS := nativeProcessFixture(t, peer)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	b, _ := nativeWorkIssue(t, f, p, peer, router, "retire-during-recovery")
	p.Stop(t, true)
	require.NoError(t, stopMASS(syscall.SIGTERM))
	peer.mass, _ = configureNativeMASS(t, f, config, massData)
	gate := &nativeOpenGate{entered: make(chan struct{}), release: make(chan struct{})}
	finishResume := sync.OnceFunc(func() { close(gate.release) })
	defer finishResume()
	peer.resumeGates.Store(peer.nativeID(t, b.SessionID), gate)
	p = f.Start()
	select {
	case <-gate.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("Core did not resume the original Session")
	}
	issue := corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+b.OwnerID)
	token := corefixture.RoleToken(t, f, b)
	status, _ := corefixture.RequestMCPTool(t, p.Endpoint, "cancel_issue", token, corefixture.CancelIssue("cancel-during-recovery", issue.Revision))
	require.Equal(t, 409, status)
	finishResume()
	ready := corefixture.WaitBinding(t, p, "issue", b.OwnerID, "ready")
	require.Equal(t, b.ID, ready.ID)
	require.Equal(t, b.Namespace+"/"+b.Name, ready.Namespace+"/"+ready.Name)
	require.Equal(t, issue, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+b.OwnerID))
}

func TestIssueSessionOwnerLostResumeReply(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	f, config, _, massData, _, stopMASS := nativeProcessFixture(t, peer)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	b, _ := nativeWorkIssue(t, f, p, peer, startRoleMCP(t, f, router), "issue-lost-resume")
	waiting := corefixture.RoleWork[issuepkg.Issue](t, p, corefixture.RoleToken(t, f, b), "update_issue_block", issueBlockArgs("wait", 1, corefixture.MarkdownReply("Confirm implementation")))
	p.Stop(t, true)
	crashNativeMASS(t, peer, stopMASS)
	endpoint, mass, token, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), massData)
	peer.mass = mass
	requireUnconfirmedNativeSession(t, mass, b)
	require.NoError(t, rpcfixture.DiscardResult(mass.ResumeSessionV7(t.Context(), resource.SessionRef{Namespace: router.Namespace, Name: router.Name}, resource.SessionResumeV7{})))
	var calls atomic.Int32
	dropped := make(chan struct{}, 1)
	proxy := corefixture.DropRPCResponse(t, endpoint, func(method string) bool {
		return method == "session/resume" && calls.Add(1) == 1
	}, func() { dropped <- struct{}{} })
	path := f.SeedToken("massd-lost.token", token)
	corefixture.WriteFile(t, f.Config, config+fmt.Sprintf("massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, path))
	p = f.Start()
	select {
	case <-dropped:
	case <-time.After(8 * time.Second):
		t.Fatal("missing Resume response was not exercised")
	}
	ready := corefixture.WaitBinding(t, p, "issue", b.OwnerID, "ready")
	require.Equal(t, b.ID, ready.ID)
	require.Equal(t, b.SessionID, ready.SessionID)
	require.Equal(t, b.Namespace+"/"+b.Name, ready.Namespace+"/"+ready.Name)
	require.Equal(t, waiting, corefixture.RoleWork[issuepkg.Issue](t, p, corefixture.RoleToken(t, f, ready), "get_issue", struct{}{}))
	require.True(t, ready.PreviousOwnerUnknown)
	routeNextIssueTask(t, f, p, peer, ready)
	require.EqualValues(t, 1, calls.Load())
}

func TestArchivedIssueChatAfterRestart(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"immediate", "capacity-retry", "unconfirmed"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			testArchivedIssueChat(t, scenario)
		})
	}
}

func testArchivedIssueChat(t *testing.T, scenario string) {
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	f := corefixture.New(t)
	var unavailable atomic.Bool
	var attempts atomic.Int32
	f.ConfigureExecution(corefixture.ControlRPC(t, boundary.URL, func(method string) (string, string, bool) {
		if method == "session/resume" {
			if attempts.Add(1) == 1 && scenario == "unconfirmed" {
				return "outcome_unknown", "operation_unconfirmed", true
			}
			return "conflict", runtime.ResumeReasonCapacity, unavailable.Load()
		}
		return "", "", false
	}, nil))
	p := f.Start()
	original, _ := workBoundaryIssue(t, f, p)
	p.Stop(t, false)
	ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
	_, err := boundary.Svc.ArchiveSession(ref)
	require.NoError(t, err)

	p = f.Start()
	require.Eventually(t, func() bool {
		b := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
		return b.State == "pending" && b.LastError == "session_archived"
	}, 8*time.Second, 25*time.Millisecond)
	workspace := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID+"?view=workspace")
	require.Equal(t, "session_archived", workspace.LastError)
	require.Equal(t, original.Namespace+"/"+original.Name, workspace.Namespace+"/"+workspace.Name)
	stored, err := boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.True(t, stored.Spec.Archived)
	require.Equal(t, original.Namespace+"/"+original.Name, stored.Metadata.Namespace+"/"+stored.Metadata.Name)

	prompt := func(text string) (int, []byte) {
		return corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/session-bindings/"+original.ID+"/chat", "", map[string]any{"action": "prompt", "text": text, "target": chatFixtureTarget(original)})
	}
	var unresolvedStart string
	if scenario == "unconfirmed" {
		status, body := prompt("unconfirmed resume")
		require.Equal(t, http.StatusServiceUnavailable, status, string(body))
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
		require.NotNil(t, current.Recovery)
		unresolvedStart = current.Recovery.ResumeStartedAt
		require.NotEmpty(t, unresolvedStart)
		require.Eventually(t, func() bool {
			b := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
			return b.LastError == "session_archived"
		}, 5*time.Second, 25*time.Millisecond)
	}
	if scenario == "capacity-retry" {
		unavailable.Store(true)
		status, body := prompt("first rejected prompt")
		require.Equal(t, http.StatusConflict, status, string(body))
		require.EqualValues(t, 1, attempts.Load())
		time.Sleep(14 * time.Second)
		require.EqualValues(t, 1, attempts.Load())
		status, body = prompt("second rejected prompt")
		require.Equal(t, http.StatusConflict, status, string(body))
		require.EqualValues(t, 2, attempts.Load())
		require.Eventually(t, func() bool {
			b := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
			return b.LastError == "session_archived" && b.Namespace == original.Namespace && b.Name == original.Name
		}, 5*time.Second, 25*time.Millisecond)
		unavailable.Store(false)
	}
	status, body := prompt("continue")
	require.Equal(t, http.StatusOK, status, string(body))
	stored, err = boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.False(t, stored.Spec.Archived)
	boundary.Driver.Mu.Lock()
	inputs := boundary.Driver.Inputs[boundary.NativeID(t, original.SessionID)]
	boundary.Driver.Mu.Unlock()
	require.Len(t, inputs, 2)
	require.Equal(t, "continue", inputs[1].Content[0].Text.Text)
	ready := corefixture.WaitBinding(t, p, "issue", original.OwnerID, "ready")
	if scenario == "unconfirmed" {
		require.Equal(t, unresolvedStart, ready.Recovery.ResumeStartedAt)
	}
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.SessionID, ready.SessionID)
	require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
}

func TestArchivedCompletedIssueFollowUp(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	var archives, dropped atomic.Int32
	proxy := corefixture.DropRPCResponse(t, boundary.URL, func(method string) bool {
		return method == "session/archive" && archives.Add(1) == 1
	}, func() { dropped.Add(1) })
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	input := corefixture.TriggerInput("consultation")
	source := corefixture.SubmitTriggerInput(t, p, f, input)
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("consultation", f.Dir, source))
	id := decision.Targets[0].IssueID
	binding := corefixture.WaitBinding(t, p, "issue", id, "ready")
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", id)
	issue := startRoleMCP(t, f, binding)
	done := mcpWork[issuepkg.Issue](t, issue, "complete_issue", corefixture.CompleteIssue("done", 1, source.MessageID))
	ref := resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name}
	waitIssueArchive(t, boundary, p, binding)
	require.EqualValues(t, 1, dropped.Load())
	require.EqualValues(t, 1, archives.Load())
	follow := corefixture.TriggerInput("follow-up")
	follow.Message.ThreadID = input.Message.ThreadID
	received := corefixture.SubmitTriggerInput(t, p, f, follow)
	eventID := corefixture.WaitDelivered(t, p, received.MessageID, "issue", id)
	current, err := boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.False(t, current.Spec.Archived)
	require.Equal(t, binding.Namespace+"/"+binding.Name, current.Metadata.Namespace+"/"+current.Metadata.Name)
	require.Equal(t, done, mcpWork[issuepkg.Issue](t, issue, "get_issue", struct{}{}))
	waitIssueArchive(t, boundary, p, binding)
	require.EqualValues(t, 2, archives.Load())
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	require.Len(t, boundary.Driver.Inputs[boundary.NativeID(t, binding.SessionID)], 2)
	require.Contains(t, boundary.Driver.Inputs[boundary.NativeID(t, binding.SessionID)][1].Content[0].Text.Text, eventID)
}

func TestSessionChatArchiveBeforePrompt(t *testing.T) {
	t.Parallel()
	const promptID, promptText, changedText = "archive-race-user-prompt", "late archive", "different text"
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lostReceipt=%t", lost), func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			boundary.Driver.AllowResume = true
			var armed atomic.Bool
			var paused atomic.Bool
			arrived, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			inputs := func() map[string][]runtime.Input {
				boundary.Driver.Mu.Lock()
				defer boundary.Driver.Mu.Unlock()
				snapshot := make(map[string][]runtime.Input, len(boundary.Driver.Inputs))
				for target, dispatched := range boundary.Driver.Inputs {
					snapshot[target] = slices.Clone(dispatched)
				}
				return snapshot
			}
			type checkpoint struct {
				method string
				params json.RawMessage
				reply  json.RawMessage
				inputs map[string][]runtime.Input
			}
			var traceMu sync.Mutex
			var trace []checkpoint
			record := func(step checkpoint) {
				traceMu.Lock()
				defer traceMu.Unlock()
				trace = append(trace, step)
			}
			traceSnapshot := func() []checkpoint {
				traceMu.Lock()
				defer traceMu.Unlock()
				return slices.Clone(trace)
			}
			proxy := corefixture.ProxyRPCWithResponses(t, boundary.URL, func(method string, params json.RawMessage, _ func()) bool {
				if !armed.Load() {
					return false
				}
				if method == "session/prompt" && paused.CompareAndSwap(false, true) {
					record(checkpoint{method: "paused session/prompt", params: params, inputs: inputs()})
					close(arrived)
					<-release
				}
				return method == "session/resume" && lost
			}, func() {
				record(checkpoint{method: "dropped response", inputs: inputs()})
			}, func(method string, params, response json.RawMessage) {
				switch method {
				case "session/archive", "session/unarchive", "session/resume", "session/prompt":
					if armed.Load() {
						record(checkpoint{method: method, params: params, reply: response, inputs: inputs()})
					}
				}
			})
			f, _ := corefixture.EventFixture(t, proxy)
			p := f.Start()
			b, _ := workBoundaryIssue(t, f, p)
			ref := resource.SessionRef{Namespace: b.Namespace, Name: b.Name}
			mass, err := client.New(proxy, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
			require.NoError(t, err)
			defer func() { require.NoError(t, mass.Close()) }()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			before, err := mass.GetSessionV7(ctx, ref)
			require.NoError(t, err)
			baseInputs := inputs()
			chatPath := "/apis/core/v1/session-bindings/" + b.ID + "/chat"
			type chatResult struct {
				status int
				body   []byte
			}
			post := func(target map[string]any, message string) chatResult {
				status, body := corefixture.Request(t, http.MethodPost, p.Endpoint, chatPath, "", map[string]any{
					"action": "prompt", "promptId": promptID, "text": message, "target": target,
				})
				return chatResult{status, body}
			}
			armed.Store(true)
			done := make(chan chatResult, 1)
			go func() {
				defer close(done)
				done <- post(chatFixtureTarget(b), promptText)
			}()
			select {
			case <-arrived:
			case <-time.After(6 * time.Second):
				t.Fatal("missing prompt")
			}
			archived, err := mass.ArchiveSessionV7(ctx, ref, false)
			require.NoError(t, err)
			unblock()
			first, completed := <-done
			require.True(t, completed)
			firstTrace := traceSnapshot()
			firstInputs := inputs()
			current, err := mass.GetSessionV7(ctx, ref)
			require.NoError(t, err)
			wrongTarget := chatFixtureTarget(b)
			wrongTarget["sessionId"] = "wrong-native-target"
			stale := post(wrongTarget, promptText)
			staleTrace, staleInputs := traceSnapshot(), inputs()
			retried := post(chatFixtureTarget(b), promptText)
			retryInputs := inputs()
			repeated := post(chatFixtureTarget(b), promptText)
			repeatInputs := inputs()
			changed := post(chatFixtureTarget(b), changedText)

			decode := func(data []byte, into any) {
				t.Helper()
				require.NoError(t, json.Unmarshal(data, into), "%s", data)
			}
			encode := func(value any) string {
				t.Helper()
				data, err := json.Marshal(value)
				require.NoError(t, err)
				return string(data)
			}
			type promptFailure struct {
				Code    string                `json:"code"`
				Reason  string                `json:"reason"`
				Receipt rpcwire.PromptReceipt `json:"receipt"`
			}
			response := func(step checkpoint) (json.RawMessage, *promptFailure) {
				t.Helper()
				var reply struct {
					Result json.RawMessage `json:"result"`
					Error  *struct {
						Data promptFailure `json:"data"`
					} `json:"error"`
				}
				decode(step.reply, &reply)
				if reply.Error != nil {
					require.Empty(t, reply.Result)
					return nil, &reply.Error.Data
				}
				return reply.Result, nil
			}
			wireRef := rpcwire.SessionRefV7{Namespace: ref.Namespace, Name: ref.Name}
			lifecycleParams := encode(map[string]any{"sessionRef": wireRef})
			userContent := []events.ContentBlock{events.Text(promptText)}
			promptParams := func(content []events.ContentBlock) string {
				return encode(map[string]any{
					"sessionRef": wireRef, "promptId": promptID, "content": content,
					"precondition": rpcwire.PromptPrecondition{Namespace: ref.Namespace, Name: ref.Name, Agent: before.Status.Agent},
				})
			}
			require.False(t, before.Spec.Archived)
			require.NotEqual(t, events.SessionState("offline"), before.Status.State)
			native := before.Status.Agent.SessionID
			require.NotEmpty(t, native)
			require.Equal(t, b.SessionID, native)
			require.Len(t, baseInputs[native], 1)
			initial := baseInputs[native][0]
			require.Equal(t, agent.UserInputPurposeInternal, initial.Purpose)
			require.NotEmpty(t, initial.InputID)
			require.NotEqual(t, promptID, initial.InputID)
			require.Contains(t, encode(initial.Content), "Original input work-boundary")
			deliveredInputs := maps.Clone(baseInputs)
			deliveredInputs[native] = []runtime.Input{initial, {InputID: promptID, Purpose: agent.UserInputPurposeUser, Content: userContent}}
			require.Equal(t, deliveredInputs, inputs(), "only one user input at the original native target")

			methods := make([]string, 0, len(firstTrace))
			for _, step := range firstTrace {
				methods = append(methods, step.method)
			}
			lastMethod := "session/prompt"
			if lost {
				lastMethod = "dropped response"
			}
			require.Equal(t, []string{"paused session/prompt", "session/archive", "session/prompt", "session/resume", lastMethod}, methods)
			for _, step := range firstTrace[:4] {
				require.Equal(t, baseInputs, step.inputs, "%s must not send a native input", step.method)
			}
			require.JSONEq(t, promptParams(userContent), string(firstTrace[0].params))
			require.JSONEq(t, lifecycleParams, string(firstTrace[1].params))
			require.True(t, archived.Spec.Archived)
			require.Equal(t, events.SessionState("offline"), archived.Status.State)
			require.Equal(t, before.Status.Agent, archived.Status.Agent)
			require.JSONEq(t, promptParams(userContent), string(firstTrace[2].params))
			_, rejection := response(firstTrace[2])
			noDispatch := rpcwire.PromptReceipt{PromptID: promptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceUnknown}}
			require.Equal(t, &promptFailure{Code: "conflict", Reason: "session_resume_required", Receipt: noDispatch}, rejection)
			require.JSONEq(t, lifecycleParams, string(firstTrace[3].params))
			resumeResult, resumeFailure := response(firstTrace[3])
			require.Nil(t, resumeFailure)
			var resumed rpcwire.SessionV7
			decode(resumeResult, &resumed)
			for _, snapshot := range []rpcwire.SessionV7{resumed, current} {
				require.Equal(t, wireRef.Namespace, snapshot.Metadata.Namespace)
				require.Equal(t, wireRef.Name, snapshot.Metadata.Name)
				require.Equal(t, before.Status.Agent, snapshot.Status.Agent)
				require.False(t, snapshot.Spec.Archived)
				require.NotEqual(t, events.SessionState("offline"), snapshot.Status.State)
			}

			accepted := rpcwire.PromptReceipt{PromptID: promptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}, Submission: "start"}
			requireSuccess := func(result chatResult) {
				t.Helper()
				require.Equal(t, http.StatusOK, result.status, "%s", result.body)
				require.JSONEq(t, encode(accepted), string(result.body))
			}
			if lost {
				errorCode(t, first.status, first.body, http.StatusServiceUnavailable, "outcome_unknown")
				var failure struct {
					Receipt  rpcwire.PromptReceipt `json:"receipt"`
					PromptID string                `json:"promptId"`
				}
				decode(first.body, &failure)
				require.Equal(t, rejection.Receipt, failure.Receipt)
				require.Empty(t, failure.PromptID)
				require.Equal(t, baseInputs, firstTrace[4].inputs)
				require.Equal(t, baseInputs, firstInputs, "do not submit a new prompt after the Resume response is lost")
			} else {
				requireSuccess(first)
				require.JSONEq(t, promptParams(userContent), string(firstTrace[4].params))
				result, failure := response(firstTrace[4])
				require.Nil(t, failure)
				require.JSONEq(t, encode(accepted), string(result))
				require.Equal(t, deliveredInputs, firstTrace[4].inputs)
				require.Equal(t, deliveredInputs, firstInputs)
			}
			errorCode(t, stale.status, stale.body, http.StatusConflict, "conflict")
			require.Equal(t, firstTrace, staleTrace, "a stale target must not reach MASS")
			require.Equal(t, firstInputs, staleInputs)

			requireSuccess(retried)
			require.Equal(t, deliveredInputs, retryInputs, "only a confirmed target may get the input on explicit retry")
			requireSuccess(repeated)
			require.Equal(t, retryInputs, repeatInputs, "same ID and content must not dispatch again")
			errorCode(t, changed.status, changed.body, http.StatusConflict, "conflict")
			retries := traceSnapshot()[len(firstTrace):]
			require.Len(t, retries, 3)
			for _, step := range retries {
				require.Equal(t, "session/prompt", step.method)
				require.Equal(t, deliveredInputs, step.inputs)
			}
			for _, step := range retries[:2] {
				require.JSONEq(t, promptParams(userContent), string(step.params))
				result, failure := response(step)
				require.Nil(t, failure)
				require.JSONEq(t, encode(accepted), string(result))
			}
			require.JSONEq(t, promptParams([]events.ContentBlock{events.Text(changedText)}), string(retries[2].params))
			_, changedFailure := response(retries[2])
			require.Equal(t, &promptFailure{Code: "conflict", Reason: "input_identity_conflict", Receipt: noDispatch}, changedFailure)
		})
	}
}
