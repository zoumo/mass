package core_test

import (
	"bytes"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestCurrentSessionChatBoundary(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.Mu.Lock()
	boundary.Driver.Answer = func(ref string, answer any) (runtime.Acceptance, error) {
		if value, ok := answer.(map[string]any); ref == "fixture-permission" && ok && value["optionId"] == "allow-once" {
			return runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}, nil
		}
		return runtime.Acceptance{}, errors.New("unexpected interaction answer")
	}
	boundary.Driver.Mu.Unlock()
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	msg := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput("session-chat", "session-chat"))
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("session-chat", []string{msg.MessageID}, f.Dir))
	issue := corefixture.WaitBinding(t, p, "issue", route.Targets[0].IssueID, "ready")
	issueToken := corefixture.RoleToken(t, f, issue)

	create := corefixture.TicketInput(f.Dir, "session-chat")
	create.Start = true
	work := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "create_ticket", create)
	worker := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, worker.StartEventID, "sent")

	path := func(binding core.SessionBinding) string {
		return "/apis/core/v1/session-bindings/" + binding.ID + "/chat"
	}
	answer := map[string]any{"action": "answer", "interaction": "fixture-permission", "answer": map[string]string{"optionId": "allow-once"}}
	for _, binding := range []core.SessionBinding{issue, worker} {
		status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, path(binding)+"/history", "", nil)
		require.Equal(t, http.StatusOK, status, string(data))
		status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, path(binding), "", answer)
		require.Equal(t, http.StatusOK, status, string(data))
		require.Contains(t, string(data), `"interaction":"fixture-permission"`)
	}
	status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, path(router)+"/history", "", nil)
	errorCode(t, status, data, http.StatusNotFound, "not_found")
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, path(issue), "", map[string]string{"action": "unknown"})
	errorCode(t, status, data, http.StatusBadRequest, "invalid_argument")

	for _, check := range []struct {
		origin, contentType string
		status              int
	}{
		{"https://foreign.example.test", "application/json", http.StatusForbidden},
		{"", "text/plain", http.StatusBadRequest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.Endpoint+path(issue), bytes.NewBufferString(`{"action":"prompt","text":"ignore this"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", check.contentType)
		if check.origin != "" {
			req.Header.Set("Origin", check.origin)
		}
		resp, err := (&http.Client{Timeout: time.Second}).Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, check.status, resp.StatusCode)
	}

	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET body=json_set(body,'$.sessionUid','other-uid') WHERE id=?`, issue.ID)
	require.NoError(t, err)
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, path(issue), "", answer)
	errorCode(t, status, data, http.StatusConflict, "conflict")

	ticket := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+worker.OwnerID)
	corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_cancel", corefixture.TicketLifecycle("retire-session-chat", ticket))
	status, data = corefixture.Request(t, http.MethodGet, p.Endpoint, path(worker)+"/history", "", nil)
	errorCode(t, status, data, http.StatusNotFound, "not_found")
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, path(worker), "", answer)
	errorCode(t, status, data, http.StatusNotFound, "not_found")
}
