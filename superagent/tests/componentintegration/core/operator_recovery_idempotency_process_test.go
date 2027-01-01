package core_test

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestOperatorRecoveryReplayAcrossRestart(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	var lifecycle atomic.Int32
	proxy := corefixture.ControlRPC(t, endpoint, nil, func(method string) {
		if method == "session/close" || method == "session/resume" {
			lifecycle.Add(1)
		}
	})
	f, operatorFile := corefixture.EventFixture(t, proxy)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	operator, err := os.ReadFile(operatorFile)
	require.NoError(t, err)
	db := issueRecoveryDB(t, f)
	path := "/apis/core/v1/session-bindings/" + router.ID + "/recoveries"
	request := func(t *testing.T, id, mode, note string) (int, []byte) {
		return corefixture.Request(t, http.MethodPost, p.Endpoint, path, strings.TrimSpace(string(operator)), map[string]any{
			"operationId": id, "mode": mode, "acceptPossibleDuplicate": true, "reconciliation": note, "stopRuntime": mode == "replace",
		})
	}
	recoverInput := func(id, mode string) sessionpkg.Recovery {
		t.Helper()
		var receipt sessionpkg.Recovery
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, data := request(t, id, mode, "reviewed")
			if corefixture.RecoveryContention(status, data) != "" && time.Now().Before(deadline) {
				time.Sleep(25 * time.Millisecond)
				continue
			}
			require.Equal(t, http.StatusOK, status, "%s", data)
			require.NoError(t, json.Unmarshal(data, &receipt))
			return receipt
		}
	}
	accept := func(id string) {
		t.Helper()
		call := peer.next(t, "turn/start")
		require.Equal(t, peer.nativeID(t, router.SessionID), call.session)
		decodeInternalBatch(t, call, id)
		call.answer <- nativeSubmitAnswer{complete: true}
	}
	deferInput := func(name string) string {
		t.Helper()
		lost := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput(name))
		call := peer.next(t, "turn/start")
		decodeInternalBatch(t, call, lost.EventID)
		next := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput(name+"-next"))
		call.answer <- nativeSubmitAnswer{unknown: true}
		accept(next.EventID)
		corefixture.WaitRouteStatus(t, p, next.EventID, "sent")
		corefixture.WaitRouteStatus(t, p, lost.EventID, "dispatching")
		var attemptID string
		var generation int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT attempts->>'$[0].id',attempts->>'$[0].bindingGeneration'
 FROM internal_events WHERE event_id=?`, lost.EventID).Scan(&attemptID, &generation))
		require.Equal(t, router.Generation, generation)
		require.Positive(t, generation)
		require.NotEmpty(t, attemptID)
		return lost.EventID
	}
	// Keep the first receipt only as the test oracle. The retry sends just
	// the original request, as an Operator would after losing the response.
	first := deferInput("first")
	const op = "operator.retry:1"
	original := recoverInput(op, "retry")
	require.Equal(t, "completed", original.Status)
	accept(first)
	corefixture.WaitRouteStatus(t, p, first, "sent")
	var originalPrompt, retryPrompt string
	var attemptCount int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT attempts->>'$[0].promptId',
 attempts->>'$[1].promptId', json_array_length(attempts) FROM internal_events WHERE event_id=?`,
		first).Scan(&originalPrompt, &retryPrompt, &attemptCount))
	require.Equal(t, 2, attemptCount)
	require.NotEmpty(t, originalPrompt)
	require.NotEmpty(t, retryPrompt)
	require.NotEqual(t, originalPrompt, retryPrompt)
	for range 2 {
		p.Stop(t, true)
		p = f.Start()
		ready := corefixture.WaitBinding(t, p, "router", "", "ready")
		require.Equal(t, router.ID, ready.ID)
		require.NotNil(t, ready.Recovery)
		require.Equal(t, "automatic", ready.Recovery.Mode)
	}
	second := deferInput("second")
	current := func() *sessionpkg.Recovery {
		return corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+router.ID).Recovery
	}
	automatic := current()
	attempts := func() string {
		t.Helper()
		var raw string
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT attempts FROM internal_events WHERE event_id=?", second).Scan(&raw))
		return raw
	}
	before := attempts()
	require.Contains(t, before, "deferredBy")
	count := lifecycle.Load()
	require.Positive(t, count)
	require.Equal(t, original, recoverInput(op, "retry"))
	t.Run("concurrent", func(t *testing.T) {
		for range 4 {
			t.Run("replay", func(t *testing.T) {
				t.Parallel()
				status, data := request(t, op, "retry", "reviewed")
				require.Equal(t, http.StatusOK, status, "%s", data)
				var receipt sessionpkg.Recovery
				require.NoError(t, json.Unmarshal(data, &receipt))
				require.Equal(t, original, receipt)
			})
		}
	})
	status, data := request(t, op, "retry", "different")
	errorCode(t, status, data, http.StatusConflict, "conflict")
	status, data = request(t, op, "replace", "reviewed")
	errorCode(t, status, data, http.StatusConflict, "conflict")
	require.Equal(t, count, lifecycle.Load())
	require.Equal(t, before, attempts())
	require.Equal(t, automatic, current())

	replacement := recoverInput("replacement", "replace")
	ready := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, replacement.ReplacementSessionBindingID, ready.ID)
	notice := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, ready.SessionID), notice.session)
	require.Equal(t, "binding_recovered", decodeInternalBatch(t, notice)[0].Kind)
	notice.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, p, second, "superseded")
	require.Equal(t, original, recoverInput(op, "retry"))
	require.Equal(t, replacement, recoverInput("replacement", "replace"))
	require.Len(t, corefixture.Bindings(t, p), 2)
}
