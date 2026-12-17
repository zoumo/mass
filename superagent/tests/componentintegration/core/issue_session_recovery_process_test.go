package core_test

import (
	"database/sql"
	"encoding/json"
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
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestIssueSessionOwnerRecovery(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, config, adminFile := embeddedProcessFixture(t, peer)
	token, err := core.ReadOperatorToken(adminFile)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, config)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	issue, _ := nativeWorkIssue(t, f, p, peer, startRoleMCP(t, f, routerBinding), "issue-owner-recovery")
	chat := "/apis/core/v1/session-bindings/" + issue.ID + "/chat"
	waiting := corefixture.RoleWork[core.Issue](t, p, corefixture.RoleToken(t, f, issue), "update_issue_block", issueBlockArgs("wait", 1, corefixture.MarkdownReply("Confirm implementation")))
	const history = "Original Issue history before owner loss"
	sendIssueRecoveryChat(t, p, peer, issue, "Leave a history marker", "issue-history", history)

	// A killed Core leaves embedded MASS without proof of the old owner's release.
	p.Stop(t, true)
	db := issueRecoveryDB(t, f)
	setIssueOwnerRecheckFence(t, db, issue.ID, true)
	p = f.Start()
	blocked := corefixture.WaitBinding(t, p, "issue", issue.OwnerID, "blocked")
	require.Equal(t, issue.ID, blocked.ID)
	require.Equal(t, "session_native_owner_unknown", blocked.LastError)
	mass := mountedMASSClient(t, "ws"+strings.TrimPrefix(p.Endpoint, "http")+"/apis/massd", token, 8)
	ref := resource.SessionRef{SessionID: issue.SessionID}
	var original resource.Session
	require.NoError(t, mass.GetSession(t.Context(), ref, &original))
	require.Equal(t, "unknown", string(original.Status.State))
	require.Equal(t, issue.SessionUID, original.Metadata.UID)
	status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, chat+"/history", "", nil)
	require.Equal(t, http.StatusConflict, status)

	// Reattach the original Session in MASS so that it has an owner to release.
	require.NoError(t, mass.ResumeSession(t.Context(), ref, nil))
	require.Eventually(t, func() bool {
		var session resource.Session
		err := mass.GetSession(t.Context(), ref, &session)
		return err == nil && session.Status.State == "idle"
	}, 5*time.Second, 25*time.Millisecond)
	restoredTools, ok := peer.nativeConfigs.Load(issue.SessionID)
	require.True(t, ok)
	require.Equal(t, new(false), restoredTools.(nativeSubmitConfig).MultiAgent)
	require.Equal(t, new(false), restoredTools.(nativeSubmitConfig).MultiAgentV2)
	resumedPrompt, ok := peer.resumePrompts.Load(issue.SessionID)
	require.True(t, ok)
	require.Equal(t, original.Spec.SystemPrompt, resumedPrompt)
	atIdle := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+issue.ID)
	setIssueOwnerRecheckFence(t, db, issue.ID, false)
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+issue.ID)
		return current.NextAttemptAt > atIdle.NextAttemptAt
	}, 5*time.Second, 25*time.Millisecond)
	require.Equal(t, "blocked", corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+issue.ID).State)

	idle := make(chan func(), 2)
	peer.resumeIdle.Store(issue.SessionID, idle)
	closeReleasedIssueSession(t, mass, issue)
	t.Logf("MASS confirmed release of the original Session %s while Core binding %s was blocked", issue.SessionID, issue.ID)

	var publishIdle func()
	select {
	case publishIdle = <-idle:
	case <-time.After(8 * time.Second):
		t.Fatal("Core did not ask MASS to resume the released Session")
	}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var session resource.Session
		err := mass.GetSession(t.Context(), ref, &session)
		assert.NoError(collect, err)
		assert.EqualValues(collect, "unknown", session.Status.State)
		assert.NotZero(collect, session.Status.AppliedGeneration)
	}, 5*time.Second, 25*time.Millisecond)
	atResume := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+issue.ID)
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+issue.ID)
		return current.NextAttemptAt > atResume.NextAttemptAt
	}, 6*time.Second, 25*time.Millisecond)
	pending := corefixture.ReadRecord[map[string]any](t, p, "session-bindings/"+issue.ID)
	require.Equal(t, "blocked", pending["state"])
	require.NotContains(t, pending, "issueOwnerResume")
	publishIdle()

	recovered := corefixture.WaitBinding(t, p, "issue", issue.OwnerID, "ready")
	require.Equal(t, issue.ID, recovered.ID)
	require.Equal(t, issue.SessionID, recovered.SessionID)
	require.Equal(t, issue.SessionUID, recovered.SessionUID)
	require.Equal(t, issue.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+issue.OwnerID).SessionBindingID)
	require.Equal(t, waiting, corefixture.RoleWork[core.Issue](t, p, corefixture.RoleToken(t, f, recovered), "get_issue", struct{}{}))
	var online resource.Session
	require.NoError(t, mass.GetSession(t.Context(), ref, &online))
	require.Equal(t, "idle", string(online.Status.State))
	require.Equal(t, original.Spec, online.Spec)
	status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, chat+"/history", "", nil)
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, string(data), history)
	require.Empty(t, idle, "there must be no second native resume after delaying the idle observation")
}

func sendIssueRecoveryChat(t *testing.T, p *corefixture.Process, peer *nativeSubmitPeer, binding core.SessionBinding, text, workID, history string) {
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

func setIssueOwnerRecheckFence(t *testing.T, db *sql.DB, bindingID string, enabled bool) {
	t.Helper()
	patch := `json_remove(body,'$.previousOwnerUnknown')`
	if enabled {
		patch = `json_set(body,'$.previousOwnerUnknown',json('true'))`
	}
	result, err := db.ExecContext(t.Context(), "UPDATE session_bindings SET body="+patch+" WHERE id=?", bindingID)
	require.NoError(t, err)
	count, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
}

// seedIssueOwnerRebuild persists the terminal resume result and close intent
// that a completed recheck would have written before any close RPC.
func seedIssueOwnerRebuild(t *testing.T, db *sql.DB, b core.SessionBinding, session resource.Session) {
	t.Helper()
	patch, err := json.Marshal(map[string]any{
		"state": "blocked", "lastError": "session_native_owner_unknown",
		"issueOwnerUnknownRetry": map[string]any{
			"sessionId": b.SessionID, "sessionUid": b.SessionUID,
			"specGeneration": session.Metadata.Generation, "observedVersion": session.Metadata.ResourceVersion,
			"outcome": "failed", "errorCode": "conflict",
			"errorReason": resource.SessionReasonRecoveryMissing, "classification": "recovery_material_missing",
		},
		"issueOwnerRebuild": map[string]any{
			"sessionId": b.SessionID, "sessionUid": b.SessionUID,
			"specGeneration":  session.Metadata.Generation,
			"expectedVersion": session.Metadata.ResourceVersion, "closeState": "requested",
		},
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET state='blocked',next_attempt_at=?,
 body=json_patch(json_remove(body,'$.issueOwnerUnknownRetry','$.issueOwnerRebuild'),json(?)) WHERE id=?`,
		time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"), string(patch), b.ID)
	require.NoError(t, err)
}

func boundRebuildState(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var state string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT COALESCE(body->>'$.issueOwnerRebuild.closeState','') FROM session_bindings WHERE id=?`, id).Scan(&state))
	return state
}

// Closing with an attached owner is what provides release evidence.
func closeReleasedIssueSession(t *testing.T, mass *client.Client, b core.SessionBinding) {
	t.Helper()
	var released resource.Session
	require.NoError(t, mass.CloseSession(t.Context(), resource.SessionRef{SessionID: b.SessionID}, &released))
	require.Equal(t, "offline", string(released.Status.State))
	require.Equal(t, resource.SessionReasonOwnerReleased, released.Status.Reason)
	require.Equal(t, b.SessionUID, released.Metadata.UID)
}

func TestIssueSessionOwnerUnknownRetry(t *testing.T) {
	cases := []struct {
		name           string
		outcome        string
		errorCode      string
		reason         string
		diagnostic     string
		classification string
	}{
		{name: "accepted", outcome: "accepted", classification: "waiting_online"},
		{name: "conflicting-owner", outcome: "failed", errorCode: "conflict", reason: runtime.ResumeReasonOwnerConflict, diagnostic: "session_resume_failed", classification: "owner_conflict"},
		{name: "native-rejected", outcome: "failed", errorCode: "native_rejected", reason: "resume_native_rejected", diagnostic: "session_resume_failed", classification: "failed"},
		{name: "lost-reply", outcome: "outcome_unknown", errorCode: "outcome_unknown", reason: "operation_unconfirmed", diagnostic: "session_resume_outcome_unknown", classification: "outcome_unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer := newNativeSubmitPeer(t)
			f, config, adminFile := embeddedProcessFixture(t, peer)
			corefixture.WriteFile(t, f.Config, config)
			p := f.Start()
			router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
			binding, _ := nativeWorkIssue(t, f, p, peer, router, "unknown-"+tc.name)
			const history = "Issue history saved before the owner was lost"
			sendIssueRecoveryChat(t, p, peer, binding, "Remember this Issue", "history-before-retry", history)
			p.Stop(t, true)

			endpoint, mass, token, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), filepath.Join(f.Data, "massd"))
			ref := resource.SessionRef{SessionID: binding.SessionID}
			var original resource.Session
			require.NoError(t, mass.GetSession(t.Context(), ref, &original))
			require.EqualValues(t, "unknown", original.Status.State)
			require.Equal(t, binding.SessionUID, original.Metadata.UID)

			nativeRejected := tc.name == "native-rejected"
			if nativeRejected {
				peer.rejectResume.Store(binding.SessionID, true)
			}
			db := issueRecoveryDB(t, f)
			idle := make(chan func(), 2)
			peer.resumeIdle.Store(binding.SessionID, idle)
			gate := &nativeOpenGate{entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(gate.release) })
			defer release()
			if tc.name == "accepted" {
				peer.resumeGates.Store(binding.SessionID, gate)
			}
			var calls atomic.Int32
			competing := make(chan error, 1)
			proxy := corefixture.DropRPCResponse(t, endpoint, func(method string) bool {
				if method != "session/resume" || calls.Add(1) != 1 {
					return false
				}
				if tc.name == "conflicting-owner" {
					competing <- mass.ResumeSession(t.Context(), ref, nil)
				}
				return tc.name == "lost-reply"
			}, func() {})
			f.SeedToken("massd-fixture.token", token)
			corefixture.WriteFile(t, f.Config, config+fmt.Sprintf("massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, filepath.Join(f.Data, "credentials", "massd-fixture.token")))
			p = f.Start()
			if tc.name == "accepted" {
				select {
				case <-gate.entered:
				case <-time.After(8 * time.Second):
					t.Fatal("Core did not resume the unknown Session")
				}
				blocked := corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "blocked")
				require.Equal(t, "session_native_owner_unknown", blocked.LastError)
				var sessionID, sessionUID, outcome string
				var generation uint64
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT body->>'$.issueOwnerUnknownRetry.sessionId',
 body->>'$.issueOwnerUnknownRetry.sessionUid',body->>'$.issueOwnerUnknownRetry.specGeneration',
 body->>'$.issueOwnerUnknownRetry.outcome' FROM session_bindings WHERE id=?`, binding.ID).Scan(&sessionID, &sessionUID, &generation, &outcome))
				require.Equal(t, binding.SessionID, sessionID)
				require.Equal(t, binding.SessionUID, sessionUID)
				require.Equal(t, original.Metadata.Generation, generation)
				require.Equal(t, "attempted", outcome)
				release()
			}
			var publishIdle func()
			if !nativeRejected {
				select {
				case publishIdle = <-idle:
				case <-time.After(8 * time.Second):
					t.Fatal("MASS did not attach to the original Session")
				}
			}
			if tc.name == "conflicting-owner" {
				select {
				case err := <-competing:
					require.NoError(t, err)
				case <-time.After(8 * time.Second):
					t.Fatal("competing MASS control did not settle")
				}
			}
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				var outcome, code, reason string
				err := db.QueryRowContext(t.Context(), `SELECT COALESCE(body->>'$.issueOwnerUnknownRetry.outcome',''),
 COALESCE(body->>'$.issueOwnerUnknownRetry.errorCode',''),COALESCE(body->>'$.issueOwnerUnknownRetry.errorReason','')
 FROM session_bindings WHERE id=?`, binding.ID).Scan(&outcome, &code, &reason)
				assert.NoError(collect, err)
				assert.Equal(collect, tc.outcome, outcome)
				assert.Equal(collect, tc.errorCode, code)
				assert.Equal(collect, tc.reason, reason)
			}, 8*time.Second, 25*time.Millisecond)
			if tc.diagnostic != "" && publishIdle != nil {
				publishIdle()
			}

			p.Stop(t, true)
			p = f.Start()
			path := "session-bindings/" + binding.ID
			blocked := corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "blocked")
			require.Equal(t, binding.ID, blocked.ID)
			if tc.diagnostic == "" {
				require.Equal(t, "session_native_owner_unknown", blocked.LastError)
				require.Eventually(t, func() bool {
					current := corefixture.ReadRecord[core.SessionBinding](t, p, path)
					return current.NextAttemptAt > blocked.NextAttemptAt
				}, 6*time.Second, 25*time.Millisecond)
			} else {
				require.Equal(t, tc.diagnostic, blocked.LastError)
				require.Empty(t, blocked.NextAttemptAt)
				require.Never(t, func() bool { return calls.Load() > 1 }, 2300*time.Millisecond, 25*time.Millisecond)
			}
			visible := corefixture.ReadRecord[map[string]any](t, p, path)
			require.Equal(t, "blocked", visible["state"])
			require.Equal(t, tc.classification, visible["issueResumeStatus"])
			require.NotContains(t, visible, "issueOwnerUnknownRetry")
			require.NotContains(t, visible, "issueResume")
			require.NotContains(t, visible, "errorReason")
			inspection := inspectRoleBinding(t, p, adminFile, binding.ID)
			require.NotNil(t, inspection.IssueResume)
			require.Equal(t, core.IssueResumeDiagnostic{
				Classification: tc.classification, Code: tc.errorCode, Reason: tc.reason,
			}, *inspection.IssueResume)
			chat := "/apis/core/v1/" + path + "/chat/history"
			status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, chat, "", nil)
			require.Equal(t, http.StatusConflict, status)

			if tc.diagnostic == "" {
				publishIdle()
				ready := corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "ready")
				require.True(t, ready.PreviousOwnerUnknown)
				status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, chat, "", nil)
				require.Equal(t, http.StatusOK, status)
				require.Contains(t, string(data), history)
				sendIssueRecoveryChat(t, p, peer, binding, "Continue this Issue", "history-after-retry", "Issue continued on the original Session")
			}

			var observed resource.Session
			if nativeRejected {
				require.NoError(t, mass.GetSession(t.Context(), ref, &observed))
				require.Equal(t, original.Status, observed.Status)
			} else {
				require.Eventually(t, func() bool {
					return mass.GetSession(t.Context(), ref, &observed) == nil && observed.Status.State == "idle"
				}, 5*time.Second, 25*time.Millisecond)
				require.Equal(t, original.Metadata.Generation, observed.Status.AppliedGeneration)
			}
			require.Equal(t, original.Spec, observed.Spec)
			current := corefixture.ReadRecord[core.SessionBinding](t, p, path)
			require.Equal(t, binding.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+binding.OwnerID).SessionBindingID)
			require.Equal(t, binding.ID, current.ID)
			require.Equal(t, binding.SessionID, current.SessionID)
			require.Equal(t, binding.SessionUID, current.SessionUID)
			if nativeRejected {
				require.Equal(t, binding.PreviousOwnerUnknown, current.PreviousOwnerUnknown)
			}
			require.Len(t, corefixture.Bindings(t, p), 2)
			var sessions resource.SessionPage
			require.NoError(t, mass.ListSessions(t.Context(), resource.SessionQuery{Namespace: binding.Namespace}, &sessions))
			require.Len(t, sessions.Items, 1)
			require.Equal(t, binding.SessionUID, sessions.Items[0].Metadata.UID)
			requireBindingHistory(t, p, binding.ID, history)
			require.EqualValues(t, 1, calls.Load())
			peer.quiet(t, 300*time.Millisecond)
		})
	}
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
			peer := newNativeSubmitPeer(t)
			f, config, _ := embeddedProcessFixture(t, peer)
			corefixture.WriteFile(t, f.Config, config)
			p := f.Start()
			router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
			original, _ := nativeWorkIssue(t, f, p, peer, router, "unknown-rebuild-"+tc.name)
			const oldInput = "Issue input that must never be replayed"
			const oldHistory = "Original Issue history before the missing recovery material"
			sendIssueRecoveryChat(t, p, peer, original, oldInput, "before-rebuild", oldHistory)
			p.Stop(t, true)

			massToken := strings.Repeat("E", 48)
			massEndpoint, mass, factory := startRecoveryMASS(t, filepath.Join(f.Data, "massd"), massToken, nil)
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

				var current core.SessionBinding
				require.Eventually(t, func() bool {
					current = corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID)
					return current.LastError == "session_rebuild_conflict"
				}, 8*time.Second, 25*time.Millisecond)
				require.Equal(t, "blocked", current.State)
				require.Nil(t, current.Close)
				require.Equal(t, original.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)
				require.Len(t, corefixture.Bindings(t, p), 2)
				require.EqualValues(t, 1, closes.Load())
				peer.quiet(t, 300*time.Millisecond)
				return
			}
			if tc.restartOnClose {
				p.Stop(t, true)
				db := issueRecoveryDB(t, f)
				var closeState, closedVersion, replacement, currentBinding string
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT
 COALESCE(body->>'$.issueOwnerRebuild.closeState',''),
 COALESCE(body->>'$.issueOwnerRebuild.closedVersion',''),
 COALESCE(body->>'$.issueOwnerRebuild.replacementSessionBindingId',''),
 COALESCE((SELECT body->>'$.sessionBindingId' FROM issues WHERE id=?),'')
 FROM session_bindings WHERE id=?`, original.OwnerID, original.ID).Scan(
					&closeState, &closedVersion, &replacement, &currentBinding,
				))
				require.Equal(t, "close_sent", closeState)
				require.Empty(t, closedVersion)
				require.Empty(t, replacement)
				require.Equal(t, original.ID, currentBinding)
				p = f.Start()
			}

			logConflict := sync.OnceFunc(func() {
				db := issueRecoveryDB(t, f)
				var closeState, expectedVersion, sentAt, lastError string
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT
 COALESCE(body->>'$.issueOwnerRebuild.closeState',''),
 COALESCE(body->>'$.issueOwnerRebuild.expectedVersion',''),
 COALESCE(body->>'$.issueOwnerRebuild.closeSentAt',''),
 COALESCE(body->>'$.lastError','')
 FROM session_bindings WHERE id=?`, original.ID).Scan(&closeState, &expectedVersion, &sentAt, &lastError))
				var current resource.Session
				readErr := mass.GetSession(t.Context(), oldRef, &current)
				t.Logf("rebuild conflict closeState=%s expected=%s sentAt=%s lastError=%s session=%s version=%s reason=%s readErr=%v",
					closeState, expectedVersion, sentAt, lastError, current.Status.State, current.Metadata.ResourceVersion, current.Status.Reason, readErr)
			})
			var retired core.SessionBinding
			require.Eventually(t, func() bool {
				retired = corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID)
				if retired.LastError == "session_rebuild_conflict" {
					logConflict()
				}
				return retired.State == "revoked"
			}, 15*time.Second, 50*time.Millisecond, "original Issue binding was not retired")
			require.Equal(t, original.ID, retired.ID)
			ready := corefixture.WaitBinding(t, p, "issue", original.OwnerID, "ready")
			require.NotEqual(t, original.ID, ready.ID)
			require.NotEqual(t, original.SessionID, ready.SessionID)
			require.NotEqual(t, original.SessionUID, ready.SessionUID)
			require.Equal(t, original.ID, ready.PreviousSessionBindingID)
			require.Equal(t, ready.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)

			old := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID)
			require.Equal(t, "revoked", old.State)
			require.NotNil(t, old.Close)
			require.False(t, old.Close.Reusable)
			require.Equal(t, "conditional_close", old.Close.Method)
			require.Equal(t, original.SessionID, old.SessionID)
			require.Equal(t, original.SessionUID, old.SessionUID)
			visible := corefixture.ReadRecord[map[string]any](t, p, "session-bindings/"+ready.ID)
			require.Equal(t, "rebuilt", visible["issueRebuildStatus"])
			require.NotContains(t, visible, "issueOwnerRebuild")

			require.NotEqual(t, corefixture.CapabilityPath(f, original), corefixture.CapabilityPath(f, ready))
			require.FileExists(t, corefixture.CapabilityPath(f, original))
			require.FileExists(t, corefixture.CapabilityPath(f, ready))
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

			before := corefixture.Bindings(t, p)
			p.Stop(t, true)
			p = f.Start()
			restarted := corefixture.WaitBinding(t, p, "issue", original.OwnerID, "ready")
			require.Equal(t, ready.ID, restarted.ID)
			require.ElementsMatch(t, before, corefixture.Bindings(t, p))
			require.NoError(t, mass.ListSessions(t.Context(), resource.SessionQuery{Namespace: original.Namespace, Limit: 20}, &sessions))
			require.Len(t, sessions.Items, 2)
			require.EqualValues(t, 1, resumes.Load())
			require.EqualValues(t, 1, closes.Load())
			peer.quiet(t, 300*time.Millisecond)
		})
	}
}

// A Session already settled offline with confirmed missing material needs no
// further close. The stored settlement itself admits exactly one replacement.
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

	db := issueRecoveryDB(t, f)
	_, err := db.ExecContext(t.Context(), `UPDATE session_bindings SET state='blocked',
 body=json_set(body,'$.state','blocked','$.lastError','session_native_owner_unknown','$.nextAttemptAt','') WHERE id=?`, original.ID)
	require.NoError(t, err)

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
	require.Equal(t, ready.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)
	require.Zero(t, closes.Load(), "an already settled offline Session must not be closed again")
	require.Zero(t, resumes.Load(), "a settled offline Session must not be resumed")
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

// Resume results other than a settled missing-material conflict never admit a
// replacement, even when the Runtime failure looks permanent.
func TestIssueSessionOwnerRebuildRejectsNonTerminalResumeResults(t *testing.T) {
	for _, tc := range []struct {
		name           string
		code           string
		reason         string
		classification string
	}{
		{name: "capacity", code: "conflict", reason: runtime.ResumeReasonCapacity, classification: "temporarily_unavailable"},
		{name: "runtime-unavailable", code: "conflict", reason: runtime.ResumeReasonRuntimeUnavailable, classification: "temporarily_unavailable"},
		{name: "owner-conflict", code: "conflict", reason: runtime.ResumeReasonOwnerConflict, classification: "owner_conflict"},
		{name: "native-open-failed", code: "conflict", reason: "native_open_failed", classification: "failed"},
		{name: "unknown-reason", code: "conflict", reason: "future_reason", classification: "failed"},
		{name: "wrong-code", code: "internal", reason: resource.SessionReasonRecoveryMissing, classification: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newNativeSubmitPeer(t)
			f, config, _ := embeddedProcessFixture(t, peer)
			corefixture.WriteFile(t, f.Config, config)
			p := f.Start()
			router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
			original, _ := nativeWorkIssue(t, f, p, peer, router, "rebuild-reason-"+tc.name)
			p.Stop(t, true)

			massEndpoint, mass, massToken, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), filepath.Join(f.Data, "massd"))
			var resumes, closes atomic.Int32
			proxy := corefixture.ControlRPC(t, massEndpoint, func(method string) (string, string, bool) {
				if method != "session/resume" {
					return "", "", false
				}
				resumes.Add(1)
				return tc.code, tc.reason, true
			}, func(method string) {
				if method == "session/close" {
					closes.Add(1)
				}
			})
			tokenPath := f.SeedToken("massd-rebuild-guard.token", massToken)
			corefixture.WriteFile(t, f.Config, config+fmt.Sprintf(
				"massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, tokenPath,
			))
			p = f.Start()
			blocked := corefixture.WaitBinding(t, p, "issue", original.OwnerID, "blocked")
			require.Equal(t, original.ID, blocked.ID)
			require.Eventually(t, func() bool {
				return corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID).LastError == "session_resume_failed"
			}, 8*time.Second, 25*time.Millisecond)
			require.Equal(t, original.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)
			visible := corefixture.ReadRecord[map[string]any](t, p, "session-bindings/"+original.ID)
			require.Equal(t, tc.classification, visible["issueResumeStatus"])
			require.NotContains(t, visible, "issueRebuildStatus")

			require.Never(t, func() bool { return closes.Load() > 0 }, 2300*time.Millisecond, 25*time.Millisecond)
			require.EqualValues(t, 1, resumes.Load())
			require.Len(t, corefixture.Bindings(t, p), 2)
			var session resource.Session
			require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &session))
			require.Equal(t, "unknown", string(session.Status.State))
			require.Equal(t, original.SessionUID, session.Metadata.UID)
		})
	}
}

// Rebuild stays blocked while the Issue has unsettled input or the binding is
// not current, and an unsettled close is never read as replacement evidence.
func TestIssueSessionOwnerRebuildGuards(t *testing.T) {
	t.Run("dispatching-input", func(t *testing.T) {
		peer := newNativeSubmitPeer(t)
		f, config, _ := embeddedProcessFixture(t, peer)
		corefixture.WriteFile(t, f.Config, config)
		p := f.Start()
		router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
		original, _ := nativeWorkIssue(t, f, p, peer, router, "rebuild-dispatching")
		p.Stop(t, true)
		db := issueRecoveryDB(t, f)
		var eventID string
		require.NoError(t, db.QueryRowContext(t.Context(), `UPDATE internal_events SET delivery_status='dispatching',sent_at=NULL
 WHERE receiver_kind='issue' AND receiver_id=? AND delivery_status='sent' RETURNING event_id`, original.OwnerID).Scan(&eventID))
		require.NotEmpty(t, eventID)

		massEndpoint, mass, massToken, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), filepath.Join(f.Data, "massd"))
		var session resource.Session
		require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &session))
		seedIssueOwnerRebuild(t, db, original, session)
		var resumes, closes atomic.Int32
		proxy := corefixture.ControlRPC(t, massEndpoint, nil, func(method string) {
			switch method {
			case "session/resume":
				resumes.Add(1)
			case "session/close":
				closes.Add(1)
			}
		})
		tokenPath := f.SeedToken("massd-rebuild-guard.token", massToken)
		corefixture.WriteFile(t, f.Config, config+fmt.Sprintf(
			"massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, tokenPath,
		))
		p = f.Start()
		require.Never(t, func() bool {
			return closes.Load() > 0 || resumes.Load() > 0
		}, 2500*time.Millisecond, 50*time.Millisecond)
		require.Equal(t, "requested", boundRebuildState(t, db, original.ID))
		require.Equal(t, original.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)
		require.Len(t, corefixture.Bindings(t, p), 2)
		require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &session))
		require.Equal(t, "unknown", string(session.Status.State))
	})

	t.Run("previous-owner-unknown", func(t *testing.T) {
		peer := newNativeSubmitPeer(t)
		f, config, _ := embeddedProcessFixture(t, peer)
		corefixture.WriteFile(t, f.Config, config)
		p := f.Start()
		router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
		original, _ := nativeWorkIssue(t, f, p, peer, router, "rebuild-previous-owner")
		p.Stop(t, true)
		db := issueRecoveryDB(t, f)

		massEndpoint, mass, massToken, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), filepath.Join(f.Data, "massd"))
		var session resource.Session
		require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &session))
		seedIssueOwnerRebuild(t, db, original, session)
		setIssueOwnerRecheckFence(t, db, original.ID, true)
		var resumes, closes atomic.Int32
		proxy := corefixture.ControlRPC(t, massEndpoint, nil, func(method string) {
			switch method {
			case "session/resume":
				resumes.Add(1)
			case "session/close":
				closes.Add(1)
			}
		})
		tokenPath := f.SeedToken("massd-rebuild-guard.token", massToken)
		corefixture.WriteFile(t, f.Config, config+fmt.Sprintf(
			"massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, tokenPath,
		))
		p = f.Start()
		require.Never(t, func() bool {
			return closes.Load() > 0 || resumes.Load() > 0
		}, 2500*time.Millisecond, 50*time.Millisecond)
		require.Equal(t, "requested", boundRebuildState(t, db, original.ID))
		require.Len(t, corefixture.Bindings(t, p), 2)
		require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &session))
		require.Equal(t, "unknown", string(session.Status.State))
	})

	t.Run("identity-change", func(t *testing.T) {
		peer := newNativeSubmitPeer(t)
		f, config, _ := embeddedProcessFixture(t, peer)
		corefixture.WriteFile(t, f.Config, config)
		p := f.Start()
		router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
		original, _ := nativeWorkIssue(t, f, p, peer, router, "rebuild-identity-change")
		p.Stop(t, true)
		db := issueRecoveryDB(t, f)

		massEndpoint, mass, massToken, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), filepath.Join(f.Data, "massd"))
		var session resource.Session
		require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &session))
		seedIssueOwnerRebuild(t, db, original, session)
		_, err := db.ExecContext(t.Context(), `UPDATE session_bindings SET body=json_set(body,
 '$.sessionUid','other-uid','$.issueOwnerRebuild.sessionUid','other-uid') WHERE id=?`, original.ID)
		require.NoError(t, err)
		var seededState string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT state FROM session_bindings WHERE id=?`, original.ID).Scan(&seededState))
		require.Equal(t, "blocked", seededState)

		var closes atomic.Int32
		proxy := corefixture.ControlRPC(t, massEndpoint, nil, func(method string) {
			if method == "session/close" {
				closes.Add(1)
			}
		})
		tokenPath := f.SeedToken("massd-rebuild-guard.token", massToken)
		corefixture.WriteFile(t, f.Config, config+fmt.Sprintf(
			"massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, tokenPath,
		))
		p = f.Start()
		var current core.SessionBinding
		require.Eventually(t, func() bool {
			current = corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID)
			return current.LastError == "session_rebuild_conflict"
		}, 8*time.Second, 25*time.Millisecond)
		require.Equal(t, "blocked", current.State)
		require.Zero(t, closes.Load())
		require.Equal(t, "requested", boundRebuildState(t, db, original.ID))
		require.Equal(t, original.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)
		require.Len(t, corefixture.Bindings(t, p), 2)
		require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &session))
		require.Equal(t, "unknown", string(session.Status.State))
		require.Equal(t, original.SessionUID, session.Metadata.UID)
	})

	t.Run("close-unsettled", func(t *testing.T) {
		peer := newNativeSubmitPeer(t)
		f, config, _ := embeddedProcessFixture(t, peer)
		corefixture.WriteFile(t, f.Config, config)
		p := f.Start()
		router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
		original, _ := nativeWorkIssue(t, f, p, peer, router, "rebuild-close-unsettled")
		p.Stop(t, true)

		massToken := strings.Repeat("E", 48)
		massEndpoint, mass, factory := startRecoveryMASS(t, filepath.Join(f.Data, "massd"), massToken, nil)
		factory.missing.Store(&original)
		var closes atomic.Int32
		proxy := corefixture.ControlRPC(t, massEndpoint, func(method string) (string, string, bool) {
			if method != "session/close" {
				return "", "", false
			}
			closes.Add(1)
			return "outcome_unknown", "session_close_failed", true
		}, nil)
		tokenPath := f.SeedToken("massd-rebuild-guard.token", massToken)
		corefixture.WriteFile(t, f.Config, config+fmt.Sprintf(
			"massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, tokenPath,
		))
		p = f.Start()
		require.Eventually(t, func() bool { return closes.Load() > 0 }, 15*time.Second, 25*time.Millisecond)
		db := issueRecoveryDB(t, f)
		require.Eventually(t, func() bool {
			var closeState, replacement string
			err := db.QueryRowContext(t.Context(), `SELECT COALESCE(body->>'$.issueOwnerRebuild.closeState',''),
 COALESCE(body->>'$.issueOwnerRebuild.replacementSessionBindingId','') FROM session_bindings WHERE id=?`, original.ID).
				Scan(&closeState, &replacement)
			return err == nil && closeState == "close_unknown" && replacement == ""
		}, 8*time.Second, 25*time.Millisecond)
		current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID)
		require.Equal(t, "blocked", current.State)
		require.Equal(t, "session_native_owner_unknown", current.LastError)
		require.Equal(t, original.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)
		require.Len(t, corefixture.Bindings(t, p), 2)
		var session resource.Session
		require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &session))
		require.Equal(t, "unknown", string(session.Status.State))
		require.Equal(t, original.SessionUID, session.Metadata.UID)
		p.Stop(t, true)
	})

	t.Run("late-online-observation", func(t *testing.T) {
		peer := newNativeSubmitPeer(t)
		f, config, _ := embeddedProcessFixture(t, peer)
		corefixture.WriteFile(t, f.Config, config)
		p := f.Start()
		router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
		original, _ := nativeWorkIssue(t, f, p, peer, router, "rebuild-late-online")
		p.Stop(t, true)

		massEndpoint, mass, massToken, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), filepath.Join(f.Data, "massd"))
		var resumes atomic.Int32
		closeEntered := make(chan struct{}, 1)
		releaseClose := make(chan struct{})
		var hold sync.Once
		proxy := corefixture.ControlRPC(t, massEndpoint, func(method string) (string, string, bool) {
			if method != "session/resume" || resumes.Add(1) != 1 {
				return "", "", false
			}
			return "conflict", resource.SessionReasonRecoveryMissing, true
		}, func(method string) {
			if method != "session/close" {
				return
			}
			hold.Do(func() {
				closeEntered <- struct{}{}
				<-releaseClose
			})
		})
		tokenPath := f.SeedToken("massd-rebuild-guard.token", massToken)
		corefixture.WriteFile(t, f.Config, config+fmt.Sprintf(
			"massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, tokenPath,
		))
		p = f.Start()
		select {
		case <-closeEntered:
		case <-time.After(15 * time.Second):
			t.Fatal("Core did not attempt the conditional close")
		}
		ref := resource.SessionRef{SessionID: original.SessionID}
		require.NoError(t, mass.ResumeSession(t.Context(), ref, nil))
		require.Eventually(t, func() bool {
			var session resource.Session
			return mass.GetSession(t.Context(), ref, &session) == nil && session.Status.State == "idle"
		}, 8*time.Second, 25*time.Millisecond)
		close(releaseClose)

		require.Eventually(t, func() bool {
			current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID)
			return current.LastError == "session_rebuild_conflict"
		}, 8*time.Second, 25*time.Millisecond)
		current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+original.ID)
		require.Equal(t, "blocked", current.State)
		require.Equal(t, original.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+original.OwnerID).SessionBindingID)
		require.Len(t, corefixture.Bindings(t, p), 2)
		var session resource.Session
		require.NoError(t, mass.GetSession(t.Context(), ref, &session))
		require.Equal(t, "idle", string(session.Status.State))
		require.Equal(t, original.SessionUID, session.Metadata.UID)
		var sessions resource.SessionPage
		require.NoError(t, mass.ListSessions(t.Context(), resource.SessionQuery{Namespace: original.Namespace, Limit: 20}, &sessions))
		require.Len(t, sessions.Items, 1)
	})
}

func TestIssueSessionOwnerRecoveryGuards(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, config, adminFile := embeddedProcessFixture(t, peer)
	token, err := core.ReadOperatorToken(adminFile)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, config)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	type guardCase struct {
		name    string
		binding core.SessionBinding
	}
	var cases []guardCase
	for _, name := range []string{"archived", "fenced-unknown", "no-release-proof", "wrong-uid", "wrong-spec", "dispatching", "previous-owner"} {
		b, _ := nativeWorkIssue(t, f, p, peer, router, name)
		cases = append(cases, guardCase{name, b})
	}
	p.Stop(t, true)
	db := issueRecoveryDB(t, f)
	for _, tc := range cases {
		setIssueOwnerRecheckFence(t, db, tc.binding.ID, true)
	}
	p = f.Start()
	mass := mountedMASSClient(t, "ws"+strings.TrimPrefix(p.Endpoint, "http")+"/apis/massd", token, 8)
	var unsettledID string
	for _, tc := range cases {
		b := tc.binding
		blocked := corefixture.WaitBinding(t, p, "issue", b.OwnerID, "blocked")
		require.Equal(t, b.ID, blocked.ID)
		require.Equal(t, "session_native_owner_unknown", blocked.LastError)
		switch tc.name {
		case "fenced-unknown":
			continue
		case "no-release-proof":
			var closed resource.Session
			require.NoError(t, mass.CloseSession(t.Context(), resource.SessionRef{SessionID: b.SessionID}, &closed))
			require.Equal(t, "offline", string(closed.Status.State))
			require.NotEqual(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
			setIssueOwnerRecheckFence(t, db, b.ID, false)
			continue
		case "wrong-uid":
			_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET body=json_set(body,'$.sessionUid','other-uid') WHERE id=?`, b.ID)
		case "wrong-spec":
			_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET spec=json_set(spec,'$.cwd','/different') WHERE id=?`, b.ID)
		case "dispatching":
			// Simulate a lost Core settlement for input that already reached the native peer.
			err = db.QueryRowContext(t.Context(), `UPDATE internal_events SET delivery_status='dispatching',sent_at=NULL
 WHERE receiver_kind='issue' AND receiver_id=? AND delivery_status='sent' RETURNING event_id`, b.OwnerID).Scan(&unsettledID)
		}
		require.NoError(t, err)
		require.NoError(t, mass.ResumeSession(t.Context(), resource.SessionRef{SessionID: b.SessionID}, nil))
		closeReleasedIssueSession(t, mass, b)
		if tc.name == "archived" {
			require.NoError(t, mass.ArchiveSession(t.Context(), resource.SessionRef{SessionID: b.SessionID}, nil))
		}
		if tc.name != "previous-owner" {
			setIssueOwnerRecheckFence(t, db, b.ID, false)
		}
	}
	// Observe at least one more coordinator sweep and reject any native input replay.
	peer.quiet(t, 2500*time.Millisecond)
	require.Empty(t, waitInternalEvent(t, f, unsettledID, "dispatching").SentAt)
	require.Len(t, corefixture.Bindings(t, p), len(cases)+1, "original Issue bindings and one Router")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.binding
			current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID)
			require.Equal(t, "blocked", current.State)
			require.Equal(t, "session_native_owner_unknown", current.LastError)
			require.Equal(t, b.ID, corefixture.ReadRecord[core.Issue](t, p, "issues/"+b.OwnerID).SessionBindingID)
			require.Equal(t, b.SessionID, current.SessionID)
			if tc.name != "wrong-uid" {
				require.Equal(t, b.SessionUID, current.SessionUID)
			}
			var session resource.Session
			require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: b.SessionID}, &session))
			require.Equal(t, b.SessionUID, session.Metadata.UID)
			require.Equal(t, tc.name == "archived", session.Spec.Archived)
			var attempted bool
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT body->'$.issueOwnerUnknownRetry' IS NOT NULL FROM session_bindings WHERE id=?`, b.ID).Scan(&attempted))
			require.False(t, attempted)
			switch tc.name {
			case "fenced-unknown":
				require.Equal(t, "unknown", string(session.Status.State))
			case "no-release-proof":
				require.Equal(t, "offline", string(session.Status.State))
				require.NotEqual(t, resource.SessionReasonOwnerReleased, session.Status.Reason)
			default:
				require.Equal(t, "offline", string(session.Status.State))
				require.Equal(t, resource.SessionReasonOwnerReleased, session.Status.Reason)
			}
		})
	}
}

func TestIssueSessionOwnerRecoveryDoesNotReviveRetiredBinding(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, config, adminFile := embeddedProcessFixture(t, peer)
	token, err := core.ReadOperatorToken(adminFile)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, config)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	b, _ := nativeWorkIssue(t, f, p, peer, router, "retire-during-recovery")
	p.Stop(t, true)
	db := issueRecoveryDB(t, f)
	setIssueOwnerRecheckFence(t, db, b.ID, true)
	p = f.Start()
	blocked := corefixture.WaitBinding(t, p, "issue", b.OwnerID, "blocked")
	require.Equal(t, "session_native_owner_unknown", blocked.LastError)
	mass := mountedMASSClient(t, "ws"+strings.TrimPrefix(p.Endpoint, "http")+"/apis/massd", token, 8)
	ref := resource.SessionRef{SessionID: b.SessionID}
	require.NoError(t, mass.ResumeSession(t.Context(), ref, nil))
	gate := &nativeOpenGate{entered: make(chan struct{}), release: make(chan struct{})}
	finishResume := sync.OnceFunc(func() { close(gate.release) })
	defer finishResume()
	peer.resumeGates.Store(b.SessionID, gate)
	closeReleasedIssueSession(t, mass, b)
	setIssueOwnerRecheckFence(t, db, b.ID, false)
	select {
	case <-gate.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("Core did not resume the released Session")
	}

	issue := corefixture.ReadRecord[core.Issue](t, p, "issues/"+b.OwnerID)
	role := startRoleMCP(t, f, b)
	canceled := mcpWork[core.Issue](t, role, "cancel_issue", corefixture.CancelIssue("cancel-during-recovery", issue.Revision))
	require.Equal(t, "canceled", canceled.Status)
	// Return from native resume after retirement committed. The coordinator
	// must keep the retired binding fenced and proceed to its queued stop.
	finishResume()
	_ = corefixture.WaitObservedStop(t, p, "session-bindings", b.ID)
	retired := corefixture.WaitBinding(t, p, "issue", b.OwnerID, "revoked")
	require.Equal(t, b.ID, retired.ID)
	require.Equal(t, b.SessionID, retired.SessionID)
	require.Equal(t, b.SessionUID, retired.SessionUID)
	status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/session-bindings/"+b.ID+"/chat/history", "", nil)
	require.Equal(t, http.StatusConflict, status)
	peer.quiet(t, 300*time.Millisecond)
}
