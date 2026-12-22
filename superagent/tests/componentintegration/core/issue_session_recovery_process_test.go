package core_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func sendIssueRecoveryChat(t *testing.T, p *corefixture.Process, peer *nativeSubmitPeer, binding sessionpkg.SessionBinding, text, workID, history string) {
	t.Helper()
	chat := "/apis/core/v1/session-bindings/" + binding.ID + "/chat"
	done := make(chan int, 1)
	go func() {
		status, _ := corefixture.Request(t, http.MethodPost, p.Endpoint, chat, "", map[string]string{"action": "prompt", "text": text})
		done <- status
	}()
	call := peer.next(t, "turn/start")
	require.Equal(t, binding.SessionID, call.session)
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
	var released resource.Session
	require.NoError(t, mass.CloseSession(t.Context(), resource.SessionRef{SessionID: b.SessionID}, &released))
	require.Equal(t, "offline", string(released.Status.State))
	require.Equal(t, resource.SessionReasonOwnerReleased, released.Status.Reason)
	require.Equal(t, b.SessionUID, released.Metadata.UID)
}

func routeNextIssueTask(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, issue sessionpkg.SessionBinding) {
	t.Helper()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("continue-after-recovery"))
	call := peer.next(t, "turn/start")
	require.Equal(t, router.SessionID, call.session)
	decodeInternalBatch(t, call, source.EventID)
	call.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	route := corefixture.NewRoute("continue-after-recovery", f.Dir, source)
	route.Targets[0].Create, route.Targets[0].IssueID = nil, issue.OwnerID
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), route)
	require.Equal(t, issue.OwnerID, decision.Targets[0].IssueID)
	next := peer.next(t, "turn/start")
	require.Equal(t, issue.SessionID, next.session)
	next.answer <- nativeSubmitAnswer{complete: true}
	id := corefixture.WaitDelivered(t, p, source.MessageID, "issue", issue.OwnerID)
	decodeInternalBatch(t, next, id)
	peer.quiet(t, 300*time.Millisecond)
}

func TestIssueSessionOwnerUnknownRebuild(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		restartOnClose       bool
		reopenBeforeReadback bool
	}{
		{name: "inline"},
		{name: "restart-after-close", restartOnClose: true},
		{name: "reopened-before-readback", reopenBeforeReadback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			f, config, _ := embeddedProcessFixture(t, peer)
			corefixture.WriteFile(t, f.Config, config)
			p := f.Start()
			routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
			router := startRoleMCP(t, f, routerBinding)
			original, _ := nativeWorkIssue(t, f, p, peer, router, "unknown-rebuild-"+tc.name)
			oldToken := corefixture.RoleToken(t, f, original)
			const oldInput = "Issue input that must never be replayed"
			const oldHistory = "Original Issue history before the missing recovery material"
			sendIssueRecoveryChat(t, p, peer, original, oldInput, "before-rebuild", oldHistory)
			p.Stop(t, true)

			massToken := strings.Repeat("E", 48)
			massEndpoint, mass, factory := startRecoveryMASS(t, filepath.Join(f.Data, "massd"), massToken, nil)
			require.NoError(t, mass.ResumeSession(t.Context(), resource.SessionRef{SessionID: routerBinding.SessionID}, nil))
			factory.missing.Store(&original)
			oldRef := resource.SessionRef{SessionID: original.SessionID}
			var unknown resource.Session
			require.NoError(t, mass.GetSession(t.Context(), oldRef, &unknown))
			require.Equal(t, "unknown", string(unknown.Status.State))
			require.Equal(t, original.SessionUID, unknown.Metadata.UID)

			var resumes, closes atomic.Int32
			dropped := make(chan struct{}, 1)
			releaseDrop := make(chan struct{})
			release := sync.OnceFunc(func() { close(releaseDrop) })
			defer release()
			proxy := corefixture.ProxyRPC(t, massEndpoint, func(method string, _ func()) bool {
				switch method {
				case "session/resume":
					resumes.Add(1)
				case "session/close":
					attempt := closes.Add(1)
					return (tc.restartOnClose || tc.reopenBeforeReadback) && attempt == 1
				}
				return false
			}, func() {
				dropped <- struct{}{}
				if tc.reopenBeforeReadback {
					<-releaseDrop
				}
			})
			massTokenPath := f.SeedToken("massd-rebuild.token", massToken)
			corefixture.WriteFile(t, f.Config, config+fmt.Sprintf(
				"massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, massTokenPath,
			))
			p = f.Start()
			if tc.restartOnClose || tc.reopenBeforeReadback {
				select {
				case <-dropped:
				case <-time.After(15 * time.Second):
					t.Fatal("Core did not conditionally close the missing-material Session")
				}
			}
			if tc.reopenBeforeReadback {
				var closed resource.Session
				require.NoError(t, mass.GetSession(t.Context(), oldRef, &closed))
				require.Equal(t, "offline", string(closed.Status.State))
				require.Equal(t, original.SessionUID, closed.Metadata.UID)
				require.NotEqual(t, unknown.Metadata.ResourceVersion, closed.Metadata.ResourceVersion)
				factory.missing.Store(nil)
				require.NoError(t, mass.ResumeSession(t.Context(), oldRef, nil))
				var reopened resource.Session
				require.Eventually(t, func() bool {
					return mass.GetSession(t.Context(), oldRef, &reopened) == nil && reopened.Status.State == "idle"
				}, 8*time.Second, 25*time.Millisecond)
				require.Equal(t, original.SessionUID, reopened.Metadata.UID)
				require.NotEqual(t, closed.Metadata.ResourceVersion, reopened.Metadata.ResourceVersion)
				release()

				var current sessionpkg.SessionBinding
				require.Eventually(t, func() bool {
					current = corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
					return strings.HasPrefix(current.LastError, "session_prepare_conflict")
				}, 12*time.Second, 25*time.Millisecond)
				require.Equal(t, "pending", current.State)
				require.Nil(t, current.Close)
				require.Equal(t, original.ID, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)
				require.Len(t, corefixture.Bindings(t, p), 2)
				require.EqualValues(t, 1, closes.Load())
				peer.quiet(t, 300*time.Millisecond)
				return
			}
			if tc.restartOnClose {
				p.Stop(t, true)
				db := issueRecoveryDB(t, f)
				var expectedVersion, closedVersion, replacement, currentBinding string
				var mode, classification string
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT
 body->>'$.recovery.mode', body->>'$.recovery.resume.classification',
 COALESCE(body->>'$.recovery.closeExpectedVersion',''),
 COALESCE(body->>'$.recovery.closedResourceVersion',''),
 COALESCE(body->>'$.recovery.replacementSessionBindingId',''),
 COALESCE((SELECT id FROM session_bindings WHERE role='issue' AND owner_id=? AND retired_at IS NULL),'')
 FROM session_bindings WHERE id=?`, original.OwnerID, original.ID).Scan(
					&mode, &classification, &expectedVersion, &closedVersion, &replacement, &currentBinding,
				))
				require.Equal(t, "automatic", mode)
				require.Equal(t, "recovery_material_missing", classification)
				require.NotEmpty(t, expectedVersion)
				require.Empty(t, closedVersion)
				require.Empty(t, replacement)
				require.Equal(t, original.ID, currentBinding)
				p = f.Start()
			}

			var retired sessionpkg.SessionBinding
			require.Eventually(t, func() bool {
				retired = corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
				return retired.State == "revoked"
			}, 15*time.Second, 50*time.Millisecond, "original Issue binding was not retired")
			require.Equal(t, original.ID, retired.ID)
			ready := corefixture.WaitBinding(t, p, "issue", original.OwnerID, "ready")
			require.NotEqual(t, original.ID, ready.ID)
			require.NotEqual(t, original.SessionID, ready.SessionID)
			require.NotEqual(t, original.SessionUID, ready.SessionUID)
			require.Equal(t, original.ID, ready.PreviousSessionBindingID)
			require.Equal(t, ready.ID, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)

			old := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
			require.Equal(t, "revoked", old.State)
			require.NotNil(t, old.Close)
			require.False(t, old.Close.Reusable)
			require.Equal(t, "conditional_close", old.Close.Method)
			require.Equal(t, original.SessionID, old.SessionID)
			require.Equal(t, original.SessionUID, old.SessionUID)
			visible := corefixture.ReadRecord[map[string]any](t, p, "session-bindings/"+ready.ID)
			require.Equal(t, original.ID, visible["previousSessionBindingId"])
			require.NotNil(t, old.Recovery)
			require.Equal(t, ready.ID, old.Recovery.ReplacementSessionBindingID)
			require.Equal(t, ready.Name, old.Recovery.ReplacementName)
			require.Equal(t, ready.Generation, old.Recovery.ReplacementGeneration)

			require.NotEqual(t, corefixture.CapabilityPath(f, original), corefixture.CapabilityPath(f, ready))
			require.FileExists(t, corefixture.CapabilityPath(f, original))
			require.FileExists(t, corefixture.CapabilityPath(f, ready))
			code, body := corefixture.RequestMCPTool(t, p.Endpoint, "create_ticket", oldToken, corefixture.TicketInput(f.Dir, "stale-issue"))
			errorCode(t, code, body, http.StatusConflict, "stale_binding")
			requireBindingHistory(t, p, original.ID, oldHistory)
			status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/session-bindings/"+original.ID+"/chat/history", "", nil)
			require.NotEqual(t, http.StatusOK, status, "the retired binding must not dispatch chat")

			recovery := peer.next(t, "turn/start")
			require.Equal(t, ready.SessionID, recovery.session)
			batch := decodeInternalBatch(t, recovery)
			require.Len(t, batch, 1)
			require.Equal(t, "binding_recovered", batch[0].Kind)
			require.NotContains(t, recovery.text, oldInput)
			const recoveryWorkID = "binding-recovered"
			recovery.answer <- nativeSubmitAnswer{workID: recoveryWorkID}
			require.NotEmpty(t, waitInternalEvent(t, f, batch[0].ID, "sent").SentAt)
			recorded := corefixture.WorkEvents(t, p, "binding_recovered")
			require.Len(t, recorded, 1)
			require.Empty(t, recorded[0].InternalInfo)
			var previous string
			require.NoError(t, issueRecoveryDB(t, f).QueryRowContext(t.Context(),
				"SELECT internal_info->>'$.previousSessionBindingId' FROM internal_events WHERE event_id=?", recorded[0].ID).Scan(&previous))
			require.Equal(t, original.ID, previous)

			newRef := resource.SessionRef{SessionID: ready.SessionID}
			waitNewSessionState := func(state events.SessionState) {
				t.Helper()
				require.EventuallyWithT(t, func(collect *assert.CollectT) {
					var session resource.Session
					assert.NoError(collect, mass.GetSession(t.Context(), newRef, &session))
					assert.Equal(collect, state, session.Status.State)
				}, 5*time.Second, 25*time.Millisecond)
			}
			waitNewSessionState(events.Running)
			recovery.end(recoveryWorkID)
			waitNewSessionState(events.Idle)

			status, history := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/session-bindings/"+ready.ID+"/chat/history", "", nil)
			require.Equal(t, http.StatusOK, status, string(history))
			require.NotContains(t, string(history), oldInput)
			sendIssueRecoveryChat(t, p, peer, ready, "Continue on the rebuilt Session", "after-rebuild", "Issue continued on the rebuilt Session")

			var oldSession, newSession resource.Session
			require.NoError(t, mass.GetSession(t.Context(), oldRef, &oldSession))
			require.Equal(t, "offline", string(oldSession.Status.State))
			require.Empty(t, oldSession.Status.Reason, "a conditional close proves settlement, not an owner release")
			require.Equal(t, original.SessionUID, oldSession.Metadata.UID)
			require.Equal(t, oldSession.Metadata.ResourceVersion, old.Close.ResourceVersion)
			require.NoError(t, mass.GetSession(t.Context(), newRef, &newSession))
			require.Equal(t, "idle", string(newSession.Status.State))
			require.NotEqual(t, oldSession.Metadata.UID, newSession.Metadata.UID)

			require.Len(t, corefixture.Bindings(t, p), 3, "one Router and exactly one rebuilt Issue binding")
			var sessions resource.SessionPage
			require.NoError(t, mass.ListSessions(t.Context(), resource.SessionQuery{Namespace: original.Namespace, Limit: 20}, &sessions))
			require.Len(t, sessions.Items, 2, "the original and exactly one rebuilt Session")
			require.EqualValues(t, 1, resumes.Load(), "the original Session must be resumed once")
			require.EqualValues(t, 1, closes.Load(), "the original Session must be conditionally closed once")

			routeNextIssueTask(t, f, p, peer, ready)
			p.Stop(t, true)
			p = f.Start()
			restarted := corefixture.WaitBinding(t, p, "issue", original.OwnerID, "ready")
			require.Equal(t, ready.ID, restarted.ID)
			require.Len(t, corefixture.Bindings(t, p), 3)
			require.NoError(t, mass.ListSessions(t.Context(), resource.SessionQuery{Namespace: original.Namespace, Limit: 20}, &sessions))
			require.Len(t, sessions.Items, 2)
			require.EqualValues(t, 1, resumes.Load())
			require.EqualValues(t, 1, closes.Load())
			peer.quiet(t, 300*time.Millisecond)
		})
	}
}

// Recheck a persisted missing-material result without closing an offline Session again.
func TestIssueSessionOwnerRebuildUsesSettledOffline(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, config, _ := embeddedProcessFixture(t, peer)
	corefixture.WriteFile(t, f.Config, config)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	original, _ := nativeWorkIssue(t, f, p, peer, router, "unknown-rebuild-settled-offline")
	const history = "History kept after the settled missing-material close"
	sendIssueRecoveryChat(t, p, peer, original, "Keep this Issue history", "settled-offline", history)
	p.Stop(t, true)

	massToken := strings.Repeat("E", 48)
	massEndpoint, mass, factory := startRecoveryMASS(t, filepath.Join(f.Data, "massd"), massToken, nil)
	ref := resource.SessionRef{SessionID: original.SessionID}
	require.NoError(t, mass.ResumeSession(t.Context(), ref, nil))
	closeReleasedIssueSession(t, mass, original)

	factory.missing.Store(&original)
	var resumeError *runtime.OperationError
	require.ErrorAs(t, mass.ResumeSession(t.Context(), ref, nil), &resumeError)
	require.Equal(t, "conflict", resumeError.Code)
	require.Equal(t, resource.SessionReasonRecoveryMissing, resumeError.Reason)
	var settled resource.Session
	require.NoError(t, mass.GetSession(t.Context(), ref, &settled))
	require.Equal(t, "offline", string(settled.Status.State))
	require.Equal(t, resource.SessionReasonRecoveryMissing, settled.Status.Reason)
	require.Equal(t, original.SessionUID, settled.Metadata.UID)

	var closes, resumes atomic.Int32
	proxy := corefixture.ControlRPC(t, massEndpoint, nil, func(method string) {
		switch method {
		case "session/resume":
			resumes.Add(1)
		case "session/close":
			closes.Add(1)
		}
	})
	tokenPath := f.SeedToken("massd-rebuild.token", massToken)
	corefixture.WriteFile(t, f.Config, config+fmt.Sprintf(
		"massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, tokenPath,
	))
	p = f.Start()
	retired := corefixture.WaitBinding(t, p, "issue", original.OwnerID, "revoked")
	require.Equal(t, original.ID, retired.ID)
	require.NotNil(t, retired.Close)
	require.False(t, retired.Close.Reusable)
	ready := corefixture.WaitBinding(t, p, "issue", original.OwnerID, "ready")
	require.NotEqual(t, original.ID, ready.ID)
	require.Equal(t, original.ID, ready.PreviousSessionBindingID)
	require.Equal(t, ready.ID, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)
	require.Zero(t, closes.Load(), "an already settled offline Session must not be closed again")
	require.EqualValues(t, 2, resumes.Load(), "recheck the original Issue and resume the Router")
	require.Len(t, corefixture.Bindings(t, p), 3)
	var sessions resource.SessionPage
	require.NoError(t, mass.ListSessions(t.Context(), resource.SessionQuery{Namespace: original.Namespace, Limit: 20}, &sessions))
	require.Len(t, sessions.Items, 2)
	requireBindingHistory(t, p, original.ID, history)
	recovery := peer.next(t, "turn/start")
	require.Equal(t, ready.SessionID, recovery.session)
	batch := decodeInternalBatch(t, recovery)
	require.Len(t, batch, 1)
	require.Equal(t, "binding_recovered", batch[0].Kind)
	recovery.answer <- nativeSubmitAnswer{complete: true}
	require.NotEmpty(t, waitInternalEvent(t, f, batch[0].ID, "sent").SentAt)
	peer.quiet(t, 300*time.Millisecond)
}

func TestIssueSessionOwnerRetry(t *testing.T) {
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
			f, config, operator := embeddedProcessFixture(t, peer)
			corefixture.WriteFile(t, f.Config, config)
			p := f.Start()
			router := corefixture.WaitBinding(t, p, "router", "", "ready")
			b, _ := nativeWorkIssue(t, f, p, peer, startRoleMCP(t, f, router), "retry-"+tc.name)
			const history = "Original Issue history before owner loss"
			sendIssueRecoveryChat(t, p, peer, b, "Keep this history", "before-loss", history)
			p.Stop(t, true)
			endpoint, mass, token, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), filepath.Join(f.Data, "massd"))
			require.NoError(t, mass.ResumeSession(t.Context(), resource.SessionRef{SessionID: router.SessionID}, nil))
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
			require.Equal(t, b.SessionUID, ready.SessionUID)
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
	f, config, _ := embeddedProcessFixture(t, peer)
	corefixture.WriteFile(t, f.Config, config)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	b, _ := nativeWorkIssue(t, f, p, peer, router, "retire-during-recovery")
	p.Stop(t, true)
	gate := &nativeOpenGate{entered: make(chan struct{}), release: make(chan struct{})}
	finishResume := sync.OnceFunc(func() { close(gate.release) })
	defer finishResume()
	peer.resumeGates.Store(b.SessionID, gate)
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
	require.Equal(t, b.SessionUID, ready.SessionUID)
	require.Equal(t, issue, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+b.OwnerID))
}

func TestIssueSessionOwnerLostResumeReply(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, config, _ := embeddedProcessFixture(t, peer)
	corefixture.WriteFile(t, f.Config, config)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	b, _ := nativeWorkIssue(t, f, p, peer, startRoleMCP(t, f, router), "issue-lost-resume")
	waiting := corefixture.RoleWork[issuepkg.Issue](t, p, corefixture.RoleToken(t, f, b), "update_issue_block", issueBlockArgs("wait", 1, corefixture.MarkdownReply("Confirm implementation")))
	p.Stop(t, true)
	endpoint, mass, token, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), filepath.Join(f.Data, "massd"))
	require.NoError(t, mass.ResumeSession(t.Context(), resource.SessionRef{SessionID: router.SessionID}, nil))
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
	require.Equal(t, b.SessionUID, ready.SessionUID)
	require.Equal(t, waiting, corefixture.RoleWork[issuepkg.Issue](t, p, corefixture.RoleToken(t, f, ready), "get_issue", struct{}{}))
	require.True(t, ready.PreviousOwnerUnknown)
	routeNextIssueTask(t, f, p, peer, ready)
	require.EqualValues(t, 1, calls.Load())
}

func TestArchivedIssueChatAfterRestart(t *testing.T) {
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
	ref := resource.SessionRef{SessionID: original.SessionID}
	_, err := boundary.Svc.ArchiveSession(ref)
	require.NoError(t, err)

	p = f.Start()
	require.Eventually(t, func() bool {
		b := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
		return b.State == "pending" && b.LastError == "session_archived"
	}, 8*time.Second, 25*time.Millisecond)
	workspace := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID+"?view=workspace")
	require.Equal(t, "session_archived", workspace.LastError)
	require.Equal(t, original.SessionUID, workspace.SessionUID)
	stored, err := boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.True(t, stored.Spec.Archived)
	require.Equal(t, original.SessionUID, stored.Metadata.UID)

	prompt := func(text string) (int, []byte) {
		return corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/session-bindings/"+original.ID+"/chat", "", map[string]string{"action": "prompt", "text": text})
	}
	var unresolvedStart string
	if scenario == "unconfirmed" {
		status, body := prompt("unconfirmed resume")
		require.Equal(t, http.StatusConflict, status, string(body))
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
			return b.LastError == "session_archived" && b.SessionUID == original.SessionUID
		}, 5*time.Second, 25*time.Millisecond)
		unavailable.Store(false)
	}
	status, body := prompt("continue")
	require.Equal(t, http.StatusOK, status, string(body))
	stored, err = boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.False(t, stored.Spec.Archived)
	boundary.Driver.Mu.Lock()
	inputs := boundary.Driver.Inputs[original.SessionID]
	boundary.Driver.Mu.Unlock()
	require.Len(t, inputs, 2)
	require.Equal(t, "continue", inputs[1].Content[0].Text.Text)
	ready := corefixture.WaitBinding(t, p, "issue", original.OwnerID, "ready")
	if scenario == "unconfirmed" {
		require.Equal(t, unresolvedStart, ready.Recovery.ResumeStartedAt)
	}
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.SessionID, ready.SessionID)
	require.Equal(t, original.SessionUID, ready.SessionUID)
}

func TestArchivedCompletedIssueFollowUp(t *testing.T) {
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
	ref := resource.SessionRef{SessionID: binding.SessionID}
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
	require.Equal(t, binding.SessionUID, current.Metadata.UID)
	require.Equal(t, done, mcpWork[issuepkg.Issue](t, issue, "get_issue", struct{}{}))
	waitIssueArchive(t, boundary, p, binding)
	require.EqualValues(t, 2, archives.Load())
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	require.Len(t, boundary.Driver.Inputs[binding.SessionID], 2)
	require.Contains(t, boundary.Driver.Inputs[binding.SessionID][1].Content[0].Text.Text, eventID)
}

func TestSessionChatArchiveBeforePrompt(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lostReceipt=%t", lost), func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			boundary.Driver.AllowResume = true
			var armed atomic.Bool
			var prompts atomic.Int32
			arrived, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			proxy := corefixture.DropRPCResponse(t, boundary.URL, func(method string) bool {
				if method != "session/prompt" || !armed.Load() {
					return false
				}
				if prompts.Add(1) == 1 {
					close(arrived)
					<-release
					return false
				}
				return lost
			}, func() {})
			f, _ := corefixture.EventFixture(t, proxy)
			p := f.Start()
			b, _ := workBoundaryIssue(t, f, p)
			armed.Store(true)
			done := make(chan int, 1)
			go func() {
				status, _ := corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/session-bindings/"+b.ID+"/chat", "", map[string]string{"action": "prompt", "text": "late archive"})
				done <- status
			}()
			select {
			case <-arrived:
			case <-time.After(6 * time.Second):
				t.Fatal("missing prompt")
			}
			ref := resource.SessionRef{SessionID: b.SessionID}
			_, err := boundary.Svc.ArchiveSession(ref)
			require.NoError(t, err)
			unblock()
			status := <-done
			if lost {
				require.Equal(t, http.StatusServiceUnavailable, status)
			} else {
				require.Equal(t, http.StatusOK, status)
			}
			require.EqualValues(t, 2, prompts.Load())
			current, err := boundary.Svc.GetSession(ref)
			require.NoError(t, err)
			require.False(t, current.Spec.Archived)
			require.Equal(t, b.SessionUID, current.Metadata.UID)
			boundary.Driver.Mu.Lock()
			defer boundary.Driver.Mu.Unlock()
			require.Len(t, boundary.Driver.Inputs[b.SessionID], 2)
			require.Equal(t, "late archive", boundary.Driver.Inputs[b.SessionID][1].Content[0].Text.Text)
		})
	}
}
