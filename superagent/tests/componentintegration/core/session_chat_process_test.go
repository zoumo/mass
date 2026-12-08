package core_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	massstore "github.com/zoumo/mass/massd/pkg/store"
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
	status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, path(router)+"/history?order=desc", "", nil)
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
	status, data = corefixture.Request(t, http.MethodGet, p.Endpoint, path(issue)+"/history?order=desc", "", nil)
	errorCode(t, status, data, http.StatusConflict, "conflict")

	ticket := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+worker.OwnerID)
	corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_cancel", corefixture.TicketLifecycle("retire-session-chat", ticket))
	status, data = corefixture.Request(t, http.MethodGet, p.Endpoint, path(worker)+"/history?order=desc", "", nil)
	errorCode(t, status, data, http.StatusNotFound, "not_found")
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, path(worker), "", answer)
	errorCode(t, status, data, http.StatusNotFound, "not_found")
}

func TestSessionHistoryOrderThroughMASS(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	msg := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput("history-order", "history-order"))
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("history-order", []string{msg.MessageID}, f.Dir))
	issue := corefixture.WaitBinding(t, p, "issue", route.Targets[0].IssueID, "ready")

	for _, scenario := range []struct {
		name    string
		binding core.SessionBinding
		limit   int
	}{
		{"chat", issue, 100},
		{"workspace", router, 50},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			binding := scenario.binding
			ref := resource.SessionRef{SessionID: binding.SessionID}
			appendHistory := func(count int) []string {
				t.Helper()
				driver := boundary.Driver
				driverID := binding.Namespace + "/" + binding.Name
				driver.Mu.Lock()
				source := driver.Sources[driverID]
				driver.Mu.Unlock()
				ids := make([]string, 0, count)
				for index := range count {
					id := uuid.NewString()
					ids = append(ids, id)
					payload := events.AgentMessage(events.MessagePayload{
						MessageID: id,
						Content:   []events.ContentBlock{events.Text(fmt.Sprintf("stored event %d", index))},
					})
					event, err := events.NewEvent(events.EventBase{
						EventID: id, ItemID: id, Namespace: binding.Namespace, SessionName: binding.Name,
						SessionID: driverID, Time: time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC),
					}, payload, source)
					require.NoError(t, err)
					require.NoError(t, driver.Pipe.Send(t.Context(), event))
				}
				require.Eventually(t, func() bool {
					page, err := boundary.Svc.ListHistoryEvents(ref, massstore.HistoryQuery{Limit: 1, Order: "desc"})
					return err == nil && len(page.Events) == 1 && page.Events[0].EventID == ids[len(ids)-1]
				}, 5*time.Second, 20*time.Millisecond)
				return ids
			}

			path := "/apis/core/v1/session-bindings/" + binding.ID
			query := make(url.Values)
			if scenario.name == "chat" {
				path += "/chat"
			} else {
				query.Set("view", "workspace")
				query.Set("sessionId", binding.SessionID)
				query.Set("sessionUid", binding.SessionUID)
			}
			path += "/history"
			read := func(order, cursor string, statusCode int) (ids []string, next, resumeAfter string) {
				t.Helper()
				query.Set("order", order)
				query.Set("cursor", cursor)
				status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, path+"?"+query.Encode(), "", nil)
				require.Equal(t, statusCode, status, string(data))
				if status != http.StatusOK {
					return nil, "", ""
				}
				var response struct {
					Next        string
					NextCursor  string
					ResumeAfter string
					Events      []struct {
						ID, EventID string
						Payload     json.RawMessage
					}
				}
				require.NoError(t, json.Unmarshal(data, &response))
				ids = make([]string, 0, len(response.Events))
				for _, event := range response.Events {
					if scenario.name == "chat" {
						require.NotEmpty(t, event.Payload)
						ids = append(ids, event.EventID)
					} else {
						require.Empty(t, event.Payload)
						ids = append(ids, event.ID)
					}
				}
				return ids, response.Next + response.NextCursor, response.ResumeAfter
			}

			seed := appendHistory(scenario.limit + 2)
			latest, olderCursor, checkpoint := read("desc", "", http.StatusOK)
			want := slices.Clone(seed[2:])
			slices.Reverse(want)
			require.Equal(t, want, latest)
			require.NotEmpty(t, olderCursor)
			require.NotEmpty(t, checkpoint)
			read("asc", olderCursor, http.StatusBadRequest)
			read("sideways", "", http.StatusBadRequest)
			older, next, olderResume := read("desc", olderCursor, http.StatusOK)
			require.GreaterOrEqual(t, len(older), 2)
			require.Equal(t, []string{seed[1], seed[0]}, older[:2])
			require.Empty(t, next)
			require.Empty(t, olderResume)
			empty, next, emptyResume := read("asc", checkpoint, http.StatusOK)
			require.Empty(t, empty)
			require.Empty(t, next)
			require.Equal(t, checkpoint, emptyResume)

			added := appendHistory(scenario.limit + 1)
			first, next, resume := read("asc", emptyResume, http.StatusOK)
			require.Equal(t, added[:scenario.limit], first)
			require.NotEmpty(t, next)
			require.Equal(t, next, resume)
			tail, next, resume := read("asc", resume, http.StatusOK)
			require.Equal(t, added[scenario.limit:], tail)
			require.Empty(t, next)
			require.NotEqual(t, checkpoint, resume)

			if scenario.name == "workspace" {
				query.Del("view")
				diagnostic, _, diagnosticResume := read("desc", "", http.StatusOK)
				legacy, _, _ := read("", "", http.StatusOK)
				require.Equal(t, legacy, diagnostic)
				require.Empty(t, diagnosticResume)
				query.Set("view", "workspace")
				query.Set("sessionUid", "wrong-uid")
				read("asc", resume, http.StatusServiceUnavailable)
			}
		})
	}
}
