package browserfixture

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

// Give the path scenarios their own Core so extra Issues, subscriptions and
// Tickets cannot change the diagnostic and legacy workbench fixtures' totals.
func seedMessagePathObserver(t *testing.T, mux *http.ServeMux) string {
	t.Helper()
	boundary := corefixture.NewRouteBoundary(t)
	var holdRead atomic.Bool
	// Hold only Router delivery. The Issue must still verify its own Session
	// before declining the message through MCP.
	var routerKey string
	boundary.URL = corefixture.FailSessionRead(t, boundary.URL, "unavailable", "fixture_read_interrupted", func(id string) bool {
		return holdRead.Load() && id == routerKey
	})
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := startBrowserCore(t, f)
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	routerKey = routerBinding.Namespace + "/" + routerBinding.Name
	router := corefixture.RoleToken(t, f, routerBinding)
	setup := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("observer-path-setup"))
	route := corefixture.NewRoute("path-setup", f.Dir, setup)
	route.Targets[0].Create.Title = "发布准备"
	first := corefixture.Decide(t, p, router, route).Targets[0].IssueID
	firstBinding := corefixture.WaitBinding(t, p, "issue", first, "ready")
	firstToken := corefixture.RoleToken(t, f, firstBinding)
	direct := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("observer-path-direct"))
	corefixture.WaitDelivered(t, p, direct.MessageID, "issue", first)

	r := corefixture.TriggerInput("observer-path-rerouted")
	r.Message.Content[0].Text.Text = "发布前检查：请确认版本、回归结果与值班交接。"
	// Hold native acceptance until the Issue has returned the original delivery.
	m, returned := func() (model.Receipt, routing.Relation) {
		boundary.Driver.Mu.Lock()
		defer boundary.Driver.Mu.Unlock()
		msg := corefixture.SubmitTriggerInput(t, p, f, r)
		result := corefixture.RoleWork[routing.Relation](t, p, firstToken, "decline_trigger_message", routing.DeclineMessageRequest{EventID: msg.EventID, Reason: "需要值班同学一起确认"})
		return msg, result
	}()
	reroute := corefixture.NewRoute("path-reroute", f.Dir, m)
	reroute.RequestEventIDs[m.MessageID] = returned.ID
	reroute.Reason = "发布准备与值班交接分别核对各自的检查项"
	reroute.Targets[0].Create.Title = "值班交接与发布后验证"

	decision := corefixture.Decide(t, p, router, reroute)
	second := decision.Targets[0].IssueID
	secondBinding := corefixture.WaitBinding(t, p, "issue", second, "ready")
	secondToken := corefixture.RoleToken(t, f, secondBinding)

	corefixture.WaitDelivered(t, p, m.MessageID, "issue", second)

	for i := range 8 {
		create := corefixture.TicketInput(f.Dir, fmt.Sprintf("path-reference-%d", i))
		create.Title = fmt.Sprintf("检查发布材料 %d", i+1)
		create.Content = corefixture.WorkContent("发布前检查")
		create.Refs = corefixture.MessageRefs(m.MessageID)
		token := firstToken
		if i == 0 || i == 7 {
			token = secondToken
		}
		corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "create_ticket", create)
	}
	unrelated := corefixture.TicketInput(f.Dir, "path-unrelated")
	unrelated.Title = "归档旧版本日志"
	corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, firstToken, "create_ticket", unrelated)

	partialInput := corefixture.TriggerInput("observer-path-partial-return")
	corefixture.SetTriggerConversation(&partialInput, "partial")
	partial := corefixture.SubmitTriggerInput(t, p, f, partialInput)
	partialIDs := []string{partial.MessageID}
	pass := routing.RouteRequest{
		OperationID: "path-first-pass", MessageIDs: partialIDs, RequestEventIDs: map[string]string{partial.MessageID: partial.EventID},
		Reason: "两个 Issue 各自核对", Targets: []routing.RouteTarget{{IssueID: first, MessageIDs: partialIDs}, {IssueID: second, MessageIDs: partialIDs}},
	}
	dispatched := corefixture.Decide(t, p, router, pass)
	corefixture.WaitDelivered(t, p, partial.MessageID, "issue", second)
	for i, author := range []string{router, firstToken, secondToken} {
		item := corefixture.RoleWork[delivery.OutboxItem](t, p, author, "reply_trigger_message", delivery.ReplyRequest{
			OperationID: "shared", MessageID: partial.MessageID, Content: corefixture.MarkdownReply(fmt.Sprintf("Independent reply %d", i)),
		})
		result := corefixture.OutboxResult(item, "sent", "")
		if i == 2 {
			result = corefixture.OutboxResult(item, "retryable_failure", "channel_busy")
		}
		corefixture.ResultOutbox(t, p, f.Token, result)
	}
	partialReturn := corefixture.RoleWork[routing.Relation](t, p, secondToken, "decline_trigger_message", routing.DeclineMessageRequest{
		EventID: dispatched.Targets[1].EventIDs[partial.MessageID], Reason: "值班安排待澄清",
	})
	pass.OperationID, pass.Reason, pass.RequestEventIDs[partial.MessageID] = "path-second-pass", "值班安排已明确", partialReturn.ID
	pass.Targets = nil
	corefixture.Decide(t, p, router, pass)
	// Simulate incomplete retained history for a separate Message after Core has
	// validated its Ticket material. The surviving records are served by Core.
	gapInput := corefixture.TriggerInput("observer-path-material-only")
	corefixture.SetTriggerConversation(&gapInput, "gap")
	gap := corefixture.SubmitTriggerInput(t, p, f, gapInput)
	gapIDs := []string{gap.MessageID}
	gapDecision := corefixture.Decide(t, p, router, routing.RouteRequest{
		OperationID: "path-material-only",
		MessageIDs:  gapIDs, RequestEventIDs: map[string]string{gap.MessageID: gap.EventID}, Reason: "历史投递",
		Targets: []routing.RouteTarget{{IssueID: second, MessageIDs: gapIDs}},
	})
	corefixture.WaitDelivered(t, p, gap.MessageID, "issue", second)
	material := corefixture.TicketInput(f.Dir, "path-history-gap")
	material.Title = "留存材料核对"
	material.Content = corefixture.WorkContent("Review")
	material.Refs = corefixture.MessageRefs(gap.MessageID)
	gapWork := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, secondToken, "create_ticket", material)
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	result, err := db.ExecContext(t.Context(), "DELETE FROM internal_events WHERE event_id=?", gapDecision.Targets[0].EventIDs[gap.MessageID])
	require.NoError(t, err)
	deleted, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	// Seed saved diagnostic history without racing live Session dispatch.
	_, err = db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,created_at,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,delivery_status,refs)
 VALUES ('saved-reminder','reply_reminder',?1,'core','core','ticket',?2,1,'sent','[]'),
 ('saved-unconfirmed','ticket_execution_unconfirmed',?1,'core','core','issue',?3,1,'sent',json_array(json_object('kind','ticket','id',?2)))`,
		gapWork.Ticket.UpdatedAt, gapWork.Ticket.ID, second)
	require.NoError(t, err)
	holdRead.Store(true)
	input := corefixture.TriggerInput("observer-path-transition")
	corefixture.SetTriggerConversation(&input, "observer-path-transition")
	transition := corefixture.SubmitTriggerInput(t, p, f, input)
	transitionIDs := []string{transition.MessageID}
	var routedEventID atomic.Pointer[string]
	mux.HandleFunc("POST /message-path-transition/{stage}", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("stage") {
		case "deliver":
			holdRead.Store(false)
		case "route":
			var decision routing.RouteDecision
			err := callMessagePathTool(r.Context(), p, router, "route_trigger_messages", routing.RouteRequest{
				OperationID: "path-transition-route", MessageIDs: transitionIDs, RequestEventIDs: map[string]string{transition.MessageID: transition.EventID},
				Reason: "分发给发布准备", Targets: []routing.RouteTarget{{IssueID: first, MessageIDs: transitionIDs}},
			}, &decision)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if len(decision.Targets) != 1 || decision.Targets[0].EventIDs[transition.MessageID] == "" {
				http.Error(w, "route did not return an event ID", http.StatusInternalServerError)
				return
			}
			eventID := decision.Targets[0].EventIDs[transition.MessageID]
			routedEventID.Store(&eventID)
		case "return":
			holdRead.Store(true)
			eventID := routedEventID.Load()
			if eventID == nil {
				http.Error(w, "route the fixture message first", http.StatusConflict)
				return
			}
			if err := callMessagePathTool(r.Context(), p, firstToken, "decline_trigger_message", routing.DeclineMessageRequest{
				EventID: *eventID, Reason: "请重新确认当前目标",
			}, nil); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		default:
			http.Error(w, "unknown fixture stage", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /message-path-transition", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"endpoint": p.Endpoint, "messageId": transition.MessageID})
	})
	return p.Endpoint
}

func callMessagePathTool(ctx context.Context, p *corefixture.Process, token, tool string, args, out any) error {
	req, err := corefixture.NewMCPToolRequest(ctx, p.Endpoint, token, tool, args)
	if err != nil {
		return err
	}
	response := corefixture.DoMCPRequest(req)
	if response.Err != nil {
		return response.Err
	}
	if response.Status != http.StatusOK {
		return fmt.Errorf("%s returned HTTP %d: %s", tool, response.Status, response.Body)
	}
	var payload struct {
		JSONRPC string                        `json:"jsonrpc"`
		ID      int                           `json:"id"`
		Result  corefixture.MCPTestToolResult `json:"result"`
		Error   json.RawMessage               `json:"error"`
	}
	if err := json.Unmarshal(response.Body, &payload); err != nil {
		return err
	}
	if payload.JSONRPC != "2.0" || payload.ID != 1 || len(payload.Error) != 0 ||
		payload.Result.IsError || len(payload.Result.StructuredContent) == 0 {
		return fmt.Errorf("%s failed: %s", tool, response.Body)
	}
	if out != nil {
		return json.Unmarshal(payload.Result.StructuredContent, out)
	}
	return nil
}
