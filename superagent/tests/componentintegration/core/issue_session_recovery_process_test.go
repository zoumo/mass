package core_test

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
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
	const history = "Original Issue history before owner loss"
	done := make(chan int, 1)
	go func(endpoint string) {
		status, _ := corefixture.Request(t, http.MethodPost, endpoint, chat, "", map[string]string{"action": "prompt", "text": "Leave a history marker"})
		done <- status
	}(p.Endpoint)
	call := peer.next(t, "turn/start")
	require.Equal(t, issue.SessionID, call.session)
	require.Equal(t, "Leave a history marker", call.text)
	call.answer <- nativeSubmitAnswer{workID: "issue-history", complete: true, final: history}
	select {
	case status := <-done:
		require.Equal(t, http.StatusOK, status)
	case <-time.After(11 * time.Second):
		t.Fatal("chat prompt did not return")
	}
	requireBindingHistory(t, p, issue.ID, history)

	// A killed Core leaves embedded MASS without proof of the old owner's release.
	p.Stop(t, true)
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
	atIdle := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+issue.ID)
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
	var online resource.Session
	require.NoError(t, mass.GetSession(t.Context(), ref, &online))
	require.Equal(t, "idle", string(online.Status.State))
	require.Equal(t, original.Spec, online.Spec)
	status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, chat+"/history", "", nil)
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, string(data), history)
	require.Empty(t, idle, "there must be no second native resume after delaying the idle observation")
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
	for _, name := range []string{"unknown", "no-release-proof", "wrong-uid", "wrong-spec", "dispatching", "previous-owner", "resume-error"} {
		b, _ := nativeWorkIssue(t, f, p, peer, router, name)
		cases = append(cases, guardCase{name, b})
	}
	p.Stop(t, true)
	p = f.Start()
	mass := mountedMASSClient(t, "ws"+strings.TrimPrefix(p.Endpoint, "http")+"/apis/massd", token, 8)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	defer db.Close()
	var unsettledID, missingMaterialSessionID string
	for _, tc := range cases {
		b := tc.binding
		blocked := corefixture.WaitBinding(t, p, "issue", b.OwnerID, "blocked")
		require.Equal(t, b.ID, blocked.ID)
		require.Equal(t, "session_native_owner_unknown", blocked.LastError)
		switch tc.name {
		case "unknown":
			continue
		case "no-release-proof":
			var closed resource.Session
			require.NoError(t, mass.CloseSession(t.Context(), resource.SessionRef{SessionID: b.SessionID}, &closed))
			require.Equal(t, "offline", string(closed.Status.State))
			require.NotEqual(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
			continue
		case "wrong-uid":
			_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET body=json_set(body,'$.sessionUid','other-uid') WHERE id=?`, b.ID)
		case "wrong-spec":
			_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET spec=json_set(spec,'$.cwd','/different') WHERE id=?`, b.ID)
		case "dispatching":
			// Simulate a lost Core settlement for input that already reached the native peer.
			err = db.QueryRowContext(t.Context(), `UPDATE internal_events SET status='dispatching',sent_at=NULL
 WHERE json_extract(recipient,'$.issue_id')=? AND status='sent' RETURNING event_id`, b.OwnerID).Scan(&unsettledID)
		case "previous-owner":
			_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET body=json_set(body,'$.previousOwnerUnknown',json('true')) WHERE id=?`, b.ID)
		}
		require.NoError(t, err)
		require.NoError(t, mass.ResumeSession(t.Context(), resource.SessionRef{SessionID: b.SessionID}, nil))
		if tc.name == "resume-error" {
			// The next resume fails before opening a native attachment.
			vault := filepath.Join(f.Data, "massd", "private", "codex", fmt.Sprintf("%x", sha256.Sum256([]byte(b.RuntimeRef))))
			require.NoError(t, os.Remove(filepath.Join(vault, fmt.Sprintf("%x.json", sha256.Sum256([]byte(b.SessionID))))))
			missingMaterialSessionID = b.SessionID
		}
		closeReleasedIssueSession(t, mass, b)
	}
	require.Eventually(t, func() bool {
		var session resource.Session
		err := mass.GetSession(t.Context(), resource.SessionRef{SessionID: missingMaterialSessionID}, &session)
		return err == nil && session.Status.Reason == resource.SessionReasonRecoveryMissing
	}, 10*time.Second, 50*time.Millisecond, "MASS should report the resume failure on the original Session")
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
			switch tc.name {
			case "unknown":
				require.Equal(t, "unknown", string(session.Status.State))
			case "resume-error":
				require.Equal(t, "offline", string(session.Status.State))
				require.Equal(t, resource.SessionReasonRecoveryMissing, session.Status.Reason)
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
	select {
	case <-gate.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("Core did not resume the released Session")
	}

	issue := corefixture.ReadRecord[core.Issue](t, p, "issues/"+b.OwnerID)
	role := startRoleMCP(t, f, b)
	canceled := mcpWork[core.Issue](t, role, "issue_cancel", corefixture.Lifecycle("cancel-during-recovery", issue.Revision))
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
