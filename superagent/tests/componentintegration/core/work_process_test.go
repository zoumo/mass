package core_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func mcpWork[T any](t *testing.T, c *roleMCPClient, name string, request any) T {
	t.Helper()
	name, request = corefixture.MutationFixture(name, request)
	response := c.call("tools/call", map[string]any{"name": name, "arguments": request})
	require.Empty(t, response["error"], "%s", response["error"])
	var out struct {
		Result  T    `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	require.NoError(t, json.Unmarshal(response["result"], &out))
	require.False(t, out.IsError, "%s", response["result"])
	return out.Result
}

// readNotifiedReport uses only the reference actually delivered to the Issue.
func readNotifiedReport(t *testing.T, issue *roleMCPClient, event corefixture.InternalEvent, want core.Report, current bool) {
	t.Helper()
	require.Len(t, event.Refs, 1)
	var ref struct {
		Kind, ID     string
		TicketID     string `json:"ticket_id"`
		GoalRevision int    `json:"goal_revision"`
	}
	require.NoError(t, json.Unmarshal(event.Refs[0], &ref))
	require.Equal(t, "report", ref.Kind)
	require.Equal(t, want.ID, ref.ID)
	require.Equal(t, want.TicketID, ref.TicketID)
	require.Equal(t, want.Revision, ref.GoalRevision)
	read := mcpWork[struct {
		core.Report
		Current *bool `json:"current"`
	}](t, issue, "get_report", map[string]string{"ticketId": ref.TicketID, "reportId": ref.ID})
	require.NotNil(t, read.Current)
	require.Equal(t, current, *read.Current)
	want.SessionBindingID = ""
	require.Equal(t, want, read.Report)
}

func mcpWorkError(t *testing.T, c *roleMCPClient, name, want string, request any) core.Error {
	t.Helper()
	name, request = corefixture.MutationFixture(name, request)
	response := c.call("tools/call", map[string]any{"name": name, "arguments": request})
	if raw := response["error"]; len(raw) != 0 {
		var out struct {
			Error core.Error `json:"data"`
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		require.Equal(t, want, out.Error.Code, "%s", raw)
		return out.Error
	}
	var result corefixture.MCPTestToolResult
	require.NoError(t, json.Unmarshal(response["result"], &result))
	e := corefixture.DecodeMCPToolError(t, result)
	require.Equal(t, want, e.Code, "%s", result.StructuredContent)
	return e
}

func checkRoleGoalInput(t *testing.T, p *corefixture.Process, client *roleMCPClient, token, tool, field, oldField string, args map[string]any) {
	t.Helper()
	var result struct {
		Tools []struct {
			Name        string
			InputSchema struct {
				Properties map[string]json.RawMessage
				Required   []string
			}
		}
	}
	require.NoError(t, json.Unmarshal(client.call("tools/list", struct{}{})["result"], &result))
	found := false
	for _, item := range result.Tools {
		if item.Name == tool {
			found = true
			require.Contains(t, item.InputSchema.Properties, field)
			if tool != "update_ticket" {
				require.Contains(t, item.InputSchema.Required, field)
			}
			require.NotContains(t, item.InputSchema.Properties, oldField)
		}
	}
	require.True(t, found, "tool %s should be advertised", tool)

	args[oldField] = args[field]
	for _, present := range []bool{true, false} {
		if !present {
			delete(args, field)
		}
		err := mcpWorkError(t, client, tool, "invalid_argument", args)
		require.Equal(t, "invalid or unknown JSON fields", err.Message)
		status, body := corefixture.RequestMCPTool(t, p.Endpoint, tool, token, args)
		errorCode(t, status, body, http.StatusBadRequest, "invalid_argument")
	}
	delete(args, oldField)
	mcpWorkError(t, client, tool, "invalid_argument", args)
	status, body := corefixture.RequestMCPTool(t, p.Endpoint, tool, token, args)
	errorCode(t, status, body, http.StatusBadRequest, "invalid_argument")
}

func acceptance(op string, revision int, ref string) core.CompleteRequest {
	return core.CompleteRequest{OperationID: op, ExpectedRevision: revision, Reason: "Reviewed the checks", Evidence: []string{ref}}
}

func nativeWorkIssue(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, router *roleMCPClient, name string) (core.SessionBinding, core.Receipt) {
	t.Helper()
	msg := corefixture.TriggerInput(name)
	msg.Message.ThreadID, msg.ReplyTarget = corefixture.FixtureThreadID(name), nil
	source := corefixture.SubmitTriggerInput(t, p, f, msg)
	start := peer.next(t, "turn/start")
	decodeInternalBatch(t, start, source.EventID)
	// The Router only prepares the Issue. Finish its turn while the fixture owns it.
	start.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	route := corefixture.NewRoute(name, []string{source.MessageID}, f.Dir)
	route.Targets[0].Create.Goal = "Complete " + name
	decision := mcpWork[core.RouteDecision](t, router, "route_messages", route)
	summary := mcpListIssuesFixture(t, router, decision.Targets[0].IssueID)
	require.Equal(t, route.Targets[0].Create.Goal, summary.Goal)
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	first := peer.next(t, "turn/start")
	require.Equal(t, issue.SessionID, first.session)
	first.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", issue.OwnerID)
	return issue, source
}

func TestTicketNativeWorkLifecycle(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	receiver, _ := corefixture.OTLPReceiver(t, "")
	p := f.Start(corefixture.TraceTestEnv(receiver.URL)...)
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	mainBinding, source := nativeWorkIssue(t, f, p, peer, router, "work-main")
	otherBinding, other := nativeWorkIssue(t, f, p, peer, router, "work-other")
	require.Equal(t, "mass-i1", mainBinding.OwnerID)
	require.Equal(t, "mass-i2", otherBinding.OwnerID)
	issue := startRoleMCP(t, f, mainBinding)
	foreign := startRoleMCP(t, f, otherBinding)
	token := corefixture.RoleToken(t, f, mainBinding)
	long := corefixture.TriggerInput("long-ticket-material")
	long.Message.ThreadID, long.ReplyTarget = corefixture.FixtureThreadID("work-main"), nil
	long.Message.Content[0].Text.Text = strings.Repeat("界", 700)
	longReceipt := corefixture.SubmitTriggerInput(t, p, f, long)
	longEvent := peer.next(t, "turn/start")
	require.Equal(t, mainBinding.SessionID, longEvent.session)
	decodeInternalBatch(t, longEvent, longReceipt.EventID)
	longEvent.answer <- nativeSubmitAnswer{complete: true}

	checkRoleGoalInput(t, p, issue, token, "create_ticket", "goal", "requirements", map[string]any{
		"operationId": "check-create-input", "title": "Input check", "template": "default", "goal": "Verify the input contract",
	})
	create := corefixture.TicketInput("", "create")
	create.Materials = []core.Material{{Label: "Original request", MessageID: source.MessageID}, {MessageID: longReceipt.MessageID}, {URI: "notes/check.txt"}}
	pending := mcpWork[core.WorkReceipt](t, issue, "create_ticket", create)
	require.Equal(t, pending, mcpWork[core.WorkReceipt](t, issue, "create_ticket", create))
	require.Equal(t, "mass-i1-t1", pending.Ticket.ID)
	changedCreate := create
	changedCreate.Title = "Changed title"
	mcpWorkError(t, issue, "create_ticket", "conflict", changedCreate)
	require.Equal(t, "pending", pending.Ticket.Status)
	require.Equal(t, mainBinding.OwnerID, pending.Ticket.IssueID)
	require.Equal(t, create.Goal, pending.Ticket.Requirements)
	require.Equal(t, mainBinding.Workspace, pending.Ticket.Workspace)
	require.Equal(t, create.Materials, pending.Ticket.Materials)
	require.Nil(t, pending.SessionBinding)
	checkRoleGoalInput(t, p, issue, token, "update_ticket", "goal", "requirements", map[string]any{
		"operationId": "check-update-input", "ticketId": pending.Ticket.ID, "expectedRevision": pending.Ticket.Revision, "goal": "Verify the update contract",
	})
	require.Empty(t, ticketBindings(t, p))
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_session_started"))
	require.Len(t, corefixture.Bindings(t, p), 3)
	peer.quiet(t, 300*time.Millisecond)

	invalid := corefixture.TicketInput(f.Dir, "invalid")
	invalid.Materials = []core.Material{{MessageID: other.MessageID}}
	mcpWorkError(t, issue, "create_ticket", "not_found", invalid)
	mcpWorkError(t, router, "list_tickets", "forbidden", struct{}{})
	mcpWorkError(t, foreign, "get_ticket", "not_found", map[string]string{"ticketId": pending.Ticket.ID})
	mcpWorkError(t, foreign, "start_ticket", "not_found", core.StartTicketRequest{OperationID: "foreign", TicketID: pending.Ticket.ID, ExpectedRevision: 1})
	mcpWorkError(t, issue, "issue_complete", "failed_precondition", acceptance("too-early", 1, "notes/check.txt"))
	require.Len(t, corefixture.Page(t, p, "tickets").Items, 1)
	mcpWorkError(t, foreign, "create_ticket", "invalid_argument", corefixture.TicketInput("relative", "invalid-workspace"))
	explicitWorkspace := t.TempDir()
	foreignTicket := mcpWork[core.WorkReceipt](t, foreign, "create_ticket", corefixture.TicketInput(explicitWorkspace, "create"))
	require.Equal(t, "mass-i2-t1", foreignTicket.Ticket.ID)
	require.Equal(t, explicitWorkspace, foreignTicket.Ticket.Workspace)
	t.Log("default create remained pending without a Ticket Session binding or native input and cross-Issue material/start was rejected")

	type response struct {
		request core.StartTicketRequest
		corefixture.MCPHTTPResult
	}
	startResults := make(chan response, 3)
	concurrent := make(chan struct{})
	for _, op := range []string{"start-a", "start-a", "start-b"} {
		r := core.StartTicketRequest{OperationID: op, TicketID: pending.Ticket.ID, ExpectedRevision: pending.Ticket.Revision}
		req, err := corefixture.NewMCPToolRequest(t.Context(), p.Endpoint, token, "start_ticket", r)
		require.NoError(t, err)
		go func() {
			<-concurrent
			startResults <- response{r, corefixture.DoMCPRequest(req)}
		}()
	}
	close(concurrent)
	var winning []response
	for range 3 {
		select {
		case result := <-startResults:
			require.NoError(t, result.Err)
			result.Status, result.Body = corefixture.NormalizeMCPToolResult(t, result.Status, result.Body)
			if result.Status == http.StatusOK {
				winning = append(winning, result)
			} else {
				errorCode(t, result.Status, result.Body, http.StatusConflict, "conflict")
			}
		case <-time.After(11 * time.Second):
			t.Fatal("start race did not settle")
		}
	}
	require.Len(t, winning, 1)
	var created struct{ Result core.WorkReceipt }
	require.NoError(t, json.Unmarshal(winning[0].Body, &created))
	started := created.Result
	mcpWorkError(t, issue, "start_ticket", "conflict", winning[0].request)
	require.NotNil(t, started.SessionBinding)
	x := *started.SessionBinding
	require.Equal(t, started.Ticket.ID, x.OwnerID)
	require.Equal(t, 1, x.Generation)
	require.Equal(t, x.ID, started.Ticket.CurrentSessionBindingID)
	startTrace := observedTraces(t, p, "session-bindings", x.ID)
	require.Len(t, startTrace, 1)
	require.Equal(t, "creation", startTrace[0].Phase)
	require.Equal(t, []observerTrace{{TraceID: startTrace[0].TraceID, Phase: "enqueue"}},
		observedTraces(t, p, "internal-events", x.StartEventID))
	require.Len(t, ticketBindings(t, p), 1)
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_session_started"), 1)
	ticketBinding := corefixture.WaitBinding(t, p, "ticket", x.ID, "ready")
	require.Equal(t, mainBinding.Namespace, ticketBinding.Namespace)
	require.Equal(t, x.Generation, ticketBinding.Generation)
	require.Equal(t, started.Ticket.ID, ticketBinding.TicketID)
	require.Equal(t, mainBinding.OwnerID, ticketBinding.IssueID)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?mode=ro")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var storedIssue, storedTicket, storedRole string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT issues.id, tickets.id, session_bindings.role
 FROM issues JOIN tickets ON issues.id=tickets.issue_id JOIN session_bindings ON session_bindings.owner_id=tickets.id
 WHERE session_bindings.id=?`, x.ID).Scan(&storedIssue, &storedTicket, &storedRole))
	require.Equal(t, mainBinding.OwnerID, storedIssue)
	require.Equal(t, started.Ticket.ID, storedTicket)
	require.Equal(t, "ticket", storedRole)
	t.Logf("stored Issue %s owns Ticket %s with current %s binding %s", storedIssue, storedTicket, storedRole, x.ID)
	start := peer.next(t, "turn/start")
	require.Equal(t, ticketBinding.SessionID, start.session)
	materials, err := json.Marshal(create.Materials)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"events":[{"event_id":%q,"kind":"ticket_session_started","inline":true,"inlineMaterials":[1]}],"ticket":{"id":%q,"goal":%q,"goalRevision":%d,"revision":%d,"status":"active","materials":%s}}`, x.StartEventID, started.Ticket.ID, create.Goal, started.Ticket.RequirementsRevision, started.Ticket.Revision, materials), internalBatchJSON(t, start.text))
	require.Equal(t, []nativeSubmitBlock{{Type: "text", Text: start.text}}, start.blocks)
	require.Contains(t, start.text, "\n## 消息 1\n\n### 材料 1\n\n> 来源 · dws\n>\n> Original input work-main\n")
	decodeInternalBatch(t, start, x.StartEventID)
	receivedTicket := readTicketBatchSnapshot(t, start.text)
	start.accept()
	corefixture.WaitWorkEvent(t, p, x.StartEventID, "sent")
	var session resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: ticketBinding.SessionID}, &session))
	require.Contains(t, session.Spec.SystemPrompt, "Verify the result against the goal you used.")
	require.Contains(t, session.Spec.SystemPrompt, "deduplicate by event_id")
	require.Contains(t, session.Spec.SystemPrompt, "submit_report records a result against the goalRevision you worked on.")
	require.Contains(t, session.Spec.SystemPrompt, "header's ticket.materials")
	require.NotContains(t, session.Spec.SystemPrompt, "messageContent")
	require.NotNil(t, session.Spec.MCPServers)
	require.Equal(t, []runtime.MCPServer{{
		Name: "superagent", Type: runtime.MCPTransportHTTP, URL: p.Endpoint + "/apis/mcp/core_tools",
		Headers: []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{
			FileKeyRef: &mcp.FileKeyRef{Path: corefixture.CapabilityPath(f, ticketBinding), Key: "AUTHORIZATION"},
		}}},
	}}, *session.Spec.MCPServers)
	t.Log("same and different concurrent start operations produced one SessionBinding, stable Event and actual StartOrSteer receipt")

	ticket := startRoleMCP(t, f, ticketBinding)
	ticketToken := corefixture.RoleToken(t, f, ticketBinding)
	listed := string(ticket.call("tools/list", map[string]any{})["result"])
	require.Contains(t, listed, "get_ticket")
	require.NotContains(t, listed, `"get_issue"`)
	mcpWorkError(t, ticket, "get_issue", "forbidden", struct{}{})
	mcpWorkError(t, issue, "create_issue", "forbidden", create)
	require.Contains(t, listed, "submit_report")
	require.NotContains(t, listed, "ticket_complete")
	require.NotContains(t, listed, "source_query")
	require.NotContains(t, listed, "outbox")
	require.NotContains(t, listed, "binding_get")
	mcpWorkError(t, ticket, "binding_get", "forbidden", struct{}{})
	current := mcpWork[core.WorkReceipt](t, ticket, "get_ticket", struct{}{})
	require.Equal(t, started.Ticket, current.Ticket)
	require.Nil(t, current.SessionBinding)
	observed := waitTicketObservation(t, p, &x, "observing")
	require.Equal(t, ticketBinding.SessionID, observed.WorkObservation.SessionID)
	require.Equal(t, "turn-"+ticketBinding.SessionID, observed.WorkObservation.WorkID)
	material := mcpWork[core.Message](t, ticket, "get_message", map[string]string{"messageId": source.MessageID})
	require.Equal(t, source.MessageID, material.ID)
	require.Equal(t, corefixture.FixtureThreadID("work-main"), material.ThreadID)
	require.Equal(t, corefixture.TriggerInput("work-main").Message.Content, material.Content)
	require.Empty(t, material.TriggerMeta)
	longMaterial := mcpWork[core.Message](t, ticket, "get_message", map[string]string{"messageId": longReceipt.MessageID})
	require.Equal(t, longReceipt.MessageID, longMaterial.ID)
	require.Equal(t, long.Message.Content, longMaterial.Content)
	mcpWorkError(t, ticket, "get_message", "not_found", map[string]string{"messageId": other.MessageID})
	mcpWorkError(t, ticket, "get_ticket", "invalid_argument", map[string]string{"sessionBindingId": x.ID})
	mcpWorkError(t, ticket, "get_report", "forbidden", struct{}{})
	mcpWorkError(t, ticket, "submit_report", "invalid_argument", map[string]string{"operationId": "forged", "kind": "ready", "summary": "unsafe", "issueId": otherBinding.OwnerID})
	status, data := corefixture.RequestMCPTool(t, p.Endpoint, "update_ticket", ticketToken, map[string]any{
		"operationId": "self-complete", "expectedRevision": started.Ticket.Revision,
		"transition": map[string]any{"action": "complete", "reason": "Self-acceptance", "evidence": []string{"notes/check.txt"}},
	})
	errorCode(t, status, data, http.StatusBadRequest, "invalid_argument")
	status, data = corefixture.RequestMCPTool(t, p.Endpoint, "submit_report", token, struct{}{})
	errorCode(t, status, data, http.StatusForbidden, "forbidden")
	t.Log("Ticket Session stdio and authenticated HTTP reject forged identity, foreign material and Issue management")

	checkRoleGoalInput(t, p, ticket, ticketToken, "submit_report", "goalRevision", "requirementsRevision", map[string]any{
		"operationId": "check-report-input", "kind": "progress", "summary": "Verify the Report input contract", "goalRevision": receivedTicket.RequirementsRevision,
	})

	var ready core.Report
	var reviewedTicket core.Ticket
	for i, kind := range []string{"progress", "blocked", "failed", "ready"} {
		r := core.ReportRequest{
			OperationID: "report-" + kind, Kind: kind, Summary: "Ticket Session " + kind,
			Details: "Check output recorded in workspace.", Evidence: []string{"notes/check.txt"}, Questions: []string{"Inspect exit code?"}, GoalRevision: receivedTicket.RequirementsRevision,
		}
		report := mcpWork[core.Report](t, ticket, "submit_report", r)
		require.Equal(t, "mass-i1-t1-r"+strconv.Itoa(i+1), report.ID)
		require.Equal(t, report, mcpWork[core.Report](t, ticket, "submit_report", r))
		require.Equal(t, x.ID, report.SessionBindingID)
		require.Equal(t, r.Evidence, report.Evidence)
		require.Equal(t, r.Details, report.Details)
		require.Equal(t, r.Questions, report.Questions)
		require.False(t, report.Historical)
		r.Summary = "changed replay"
		mcpWorkError(t, ticket, "submit_report", "conflict", r)
		notice := peer.next(t, "turn/start")
		require.Equal(t, mainBinding.SessionID, notice.session)
		view := decodeInternalBatch(t, notice, report.EventID)[0]
		readNotifiedReport(t, issue, view, report, true)
		require.JSONEq(t, fmt.Sprintf(`{"id":%q,"ticketId":%q,"goalRevision":%d,"kind":%q,"summary":%q,"details":%q,"evidence":["notes/check.txt"],"questions":["Inspect exit code?"],"historical":false,"current":true}`, report.ID, report.TicketID, report.Revision, report.Kind, report.Summary, report.Details), string(view.Report))
		require.JSONEq(t, fmt.Sprintf(`{"id":%q,"title":%q,"goal":%q,"goalRevision":%d,"status":"active","revision":%d}`, started.Ticket.ID, started.Ticket.Title, create.Goal, started.Ticket.RequirementsRevision, started.Ticket.Revision), string(view.Ticket))
		require.NoError(t, json.Unmarshal(view.Ticket, &reviewedTicket))
		notice.answer <- nativeSubmitAnswer{complete: true}
		corefixture.WaitWorkEvent(t, p, report.EventID, "sent")
		ready = report
	}
	require.Len(t, corefixture.WorkEvents(t, p, "report_submitted"), 4)
	require.Len(t, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+started.Ticket.ID).Reports, 4)
	require.Equal(t, "active", corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+started.Ticket.ID).Status)
	require.Equal(t, "active", corefixture.ReadRecord[core.Issue](t, p, "issues/"+mainBinding.OwnerID).Status)
	review := mcpWork[struct {
		core.Report
		Current bool `json:"current"`
	}](t, issue, "get_report", map[string]string{"ticketId": started.Ticket.ID, "reportId": ready.ID})
	require.Empty(t, review.SessionBindingID)
	require.True(t, review.Current)
	review.SessionBindingID = ready.SessionBindingID
	require.Equal(t, ready, review.Report)
	require.Equal(t, ready, corefixture.ReadRecord[core.Report](t, p, "tickets/"+ready.TicketID+"/reports/"+ready.ID))
	mcpWorkError(t, foreign, "get_report", "not_found", map[string]string{"ticketId": started.Ticket.ID, "reportId": ready.ID})
	withReports := mcpWork[core.Ticket](t, issue, "get_ticket", map[string]any{
		"ticketId": started.Ticket.ID, "include": []string{"reports"},
	})
	require.Len(t, withReports.Reports, 4)
	for i, r := range withReports.Reports {
		require.Empty(t, r.SessionBindingID)
		require.Equal(t, fmt.Sprintf("%s-r%d", started.Ticket.ID, i+1), r.ID)
	}
	mcpWorkError(t, issue, "get_report", "invalid_argument", map[string]string{"ticketId": started.Ticket.ID})
	mcpWorkError(t, issue, "get_report", "invalid_argument", map[string]string{"reportId": ready.ID})
	mcpWorkError(t, issue, "get_report", "not_found", map[string]string{"ticketId": started.Ticket.ID, "reportId": foreignTicket.Ticket.ID + "-r1"})
	mcpWorkError(t, issue, "get_report", "not_found", map[string]string{"ticketId": foreignTicket.Ticket.ID, "reportId": ready.ID})
	for _, path := range []string{"reports", "reports?ticketId=" + started.Ticket.ID, "reports/" + ready.ID, "tickets/" + started.Ticket.ID + "/reports", "tickets/" + foreignTicket.Ticket.ID + "/reports/" + ready.ID} {
		status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, core.APIPrefix+"/"+path, "", nil)
		require.Equal(t, http.StatusNotFound, status, path)
	}
	mcpWorkError(t, foreign, "get_ticket", "not_found", map[string]any{
		"ticketId": started.Ticket.ID, "include": []string{"reports"},
	})
	mcpWorkError(t, issue, "issue_complete", "failed_precondition", acceptance("too-early", 1, ready.ID))
	bad := core.CompleteTicketRequest{TicketID: started.Ticket.ID, CompleteRequest: acceptance("accept", 1, ready.ID)}
	conflict := mcpWorkError(t, issue, "ticket_complete", "conflict", bad)
	require.Equal(t, started.Ticket.Revision, conflict.CurrentRevision)
	bad.ExpectedRevision, bad.Evidence = started.Ticket.Revision, nil
	mcpWorkError(t, issue, "ticket_complete", "invalid_argument", bad)

	complete := core.CompleteTicketRequest{TicketID: reviewedTicket.ID, CompleteRequest: acceptance("accept", reviewedTicket.Revision, ready.ID)}
	done := mcpWork[core.WorkReceipt](t, issue, "ticket_complete", complete)
	mcpWorkError(t, issue, "ticket_complete", "conflict", complete)
	require.Equal(t, "completed", done.Ticket.Status)
	require.Empty(t, done.Ticket.CurrentSessionBindingID)
	require.Equal(t, complete.Evidence, done.Ticket.Completion.Evidence)
	require.Equal(t, "revoked", done.SessionBinding.State)
	require.Equal(t, "requested", done.SessionBinding.Stop.Status)
	mcpWorkError(t, ticket, "get_ticket", "stale_binding", struct{}{})
	mcpWorkError(t, ticket, "get_message", "stale_binding", map[string]string{"messageId": source.MessageID})
	mcpWorkError(t, ticket, "get_internal_event", "stale_binding", map[string]string{"event_id": x.StartEventID})
	var stopped core.SessionBinding
	require.Eventually(t, func() bool {
		stopped = corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+x.ID)
		return stopped.Stop != nil && stopped.Stop.Status == "observed"
	}, 8*time.Second, 20*time.Millisecond)
	require.Equal(t, "controlAcknowledged", stopped.Stop.Receipt.Result)
	require.Equal(t, "turn-"+ticketBinding.SessionID, stopped.Stop.Receipt.Target)
	require.Equal(t, "unknown", stopped.Stop.WorkState)
	require.NotNil(t, stopped.Stop.Observation)
	require.Equal(t, "idle", stopped.Stop.Observation.State)
	require.Equal(t, "native_work_identity_not_in_live_event", stopped.Stop.ObservationGap)
	t.Logf("native interrupt acknowledged; native outcome %s, observation gap %s", stopped.Stop.WorkState, stopped.Stop.ObservationGap)

	historicalTicket := startRoleMCP(t, f, ticketBinding)
	historicalList := historicalTicket.call("tools/list", nil)
	require.Empty(t, historicalList["error"])
	var historicalTools struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(historicalList["result"], &historicalTools))
	require.Len(t, historicalTools.Tools, 1)
	require.Equal(t, "submit_report", historicalTools.Tools[0].Name)
	identity := discoverMCP(t, p.Endpoint, ticketToken)
	require.JSONEq(t, fmt.Sprintf(`{"id":%q,"role":"ticket","ownerId":%q,"generation":%d,"issueId":%q,"ticketId":%q}`,
		ticketBinding.ID, ticketBinding.OwnerID, ticketBinding.Generation, ticketBinding.IssueID, ticketBinding.TicketID), string(identity))
	late := core.ReportRequest{OperationID: "late", Kind: "progress", Summary: "Late report from retired Ticket Session", GoalRevision: x.StartGoalRevision}
	report := mcpWork[core.Report](t, historicalTicket, "submit_report", late)
	require.Equal(t, "mass-i1-t1-r5", report.ID)
	require.True(t, report.Historical)
	require.Equal(t, x.ID, report.SessionBindingID)
	require.Equal(t, report, mcpWork[core.Report](t, ticket, "submit_report", late))
	context := peer.next(t, "thread/inject_items")
	require.Equal(t, mainBinding.SessionID, context.session)
	historical := decodeInternalBatch(t, context, report.EventID)[0]
	require.Equal(t, "context_supplement", historical.Kind)
	require.Empty(t, historical.Report)
	require.Empty(t, historical.Ticket)
	readNotifiedReport(t, issue, historical, report, false)
	context.accept()
	corefixture.WaitWorkEvent(t, p, report.EventID, "sent")
	require.Equal(t, "active", corefixture.ReadRecord[core.Issue](t, p, "issues/"+mainBinding.OwnerID).Status)

	auto := corefixture.TicketInput("", "create-start")
	auto.Start = true
	second := mcpWork[core.WorkReceipt](t, issue, "create_ticket", auto)
	secondRetry := mcpWork[core.WorkReceipt](t, issue, "create_ticket", auto)
	require.Equal(t, second.Ticket, secondRetry.Ticket)
	require.Equal(t, second.SessionBinding.ID, secondRetry.SessionBinding.ID)
	require.Equal(t, "mass-i1-t2", second.Ticket.ID)
	require.Equal(t, second.Ticket.ID, second.SessionBinding.OwnerID)
	require.Equal(t, 1, second.SessionBinding.Generation)
	secondBinding := corefixture.WaitBinding(t, p, "ticket", second.SessionBinding.ID, "ready")
	require.Equal(t, mainBinding.Workspace, secondBinding.Workspace)
	final := peer.next(t, "turn/start")
	require.Equal(t, secondBinding.SessionID, final.session)
	decodeInternalBatch(t, final, second.SessionBinding.StartEventID)
	final.answer <- nativeSubmitAnswer{complete: true, final: "Verified the result. This is ordinary model output."}
	corefixture.WaitWorkEvent(t, p, second.SessionBinding.StartEventID, "sent")
	ended := waitTicketObservation(t, p, second.SessionBinding, "ended")
	reminder := checkReminderCall(t, peer, secondBinding, ended)
	reminder.answer <- nativeSubmitAnswer{workID: "ordinary-output-reminder", complete: true}
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent")
	require.Eventually(t, func() bool {
		var ended resource.Session
		return massd.GetSession(t.Context(), resource.SessionRef{SessionID: secondBinding.SessionID}, &ended) == nil && ended.Status.State == "idle"
	}, 5*time.Second, 25*time.Millisecond)
	var output store.HistoryPage
	require.NoError(t, massd.History(t.Context(), resource.SessionRef{SessionID: secondBinding.SessionID}, store.HistoryQuery{}, &output))
	history, err := json.Marshal(output)
	require.NoError(t, err)
	require.Contains(t, string(history), "This is ordinary model output.")
	require.Empty(t, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+second.Ticket.ID).Reports)
	mcpWorkError(t, issue, "get_report", "not_found", map[string]string{"ticketId": second.Ticket.ID, "reportId": ready.ID})
	require.Equal(t, "active", corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+second.Ticket.ID).Status)
	mcpWorkError(t, issue, "issue_complete", "failed_precondition", acceptance("accept-issue", 1, ready.ID))
	mcpWork[core.WorkReceipt](t, issue, "ticket_complete", core.CompleteTicketRequest{TicketID: second.Ticket.ID, CompleteRequest: acceptance("accept-second", second.Ticket.Revision, "notes/check.txt")})
	require.Equal(t, "active", corefixture.ReadRecord[core.Issue](t, p, "issues/"+mainBinding.OwnerID).Status)

	mcpWorkError(t, issue, "issue_complete", "failed_precondition", acceptance("missing-report", 1, started.Ticket.ID+"-r999"))
	mcpWorkError(t, issue, "issue_complete", "failed_precondition", acceptance("historical-report", 1, report.ID))
	require.Equal(t, "active", corefixture.ReadRecord[core.Issue](t, p, "issues/"+mainBinding.OwnerID).Status)

	issueComplete := acceptance("accept-issue", 1, ready.ID)
	finished := mcpWork[core.Issue](t, issue, "issue_complete", issueComplete)
	require.Equal(t, "completed", finished.Status)
	require.Equal(t, issueComplete.Reason, finished.Completion.Reason)
	mcpWorkError(t, issue, "issue_complete", "conflict", issueComplete)
	mcpWorkError(t, issue, "create_ticket", "failed_precondition", corefixture.TicketInput(f.Dir, "after-completion"))
	followUp := corefixture.TriggerInput("new-source-after-complete")
	followUp.Message.ThreadID, followUp.ReplyTarget = corefixture.FixtureThreadID("work-main"), nil
	follow := corefixture.SubmitTriggerInput(t, p, f, followUp)
	call := peer.next(t, "turn/start")
	require.Equal(t, mainBinding.SessionID, call.session)
	decodeInternalBatch(t, call, follow.EventID)
	call.accept()
	corefixture.WaitRouteStatus(t, p, follow.EventID, "sent")
	require.Equal(t, finished, corefixture.ReadRecord[core.Issue](t, p, "issues/"+mainBinding.OwnerID))
	mcpWork[core.WorkReceipt](t, foreign, "ticket_cancel", corefixture.TicketLifecycle("cancel-foreign-ticket", foreignTicket.Ticket))
	mcpWorkError(t, foreign, "issue_complete", "failed_precondition", acceptance("foreign-report", 1, ready.ID))
	require.Equal(t, "active", corefixture.ReadRecord[core.Issue](t, p, "issues/"+otherBinding.OwnerID).Status)
	require.Len(t, ticketBindings(t, p), 2)
	t.Log("Report and turn completion left business state active; explicit acceptance retained its evidence; a real follow-up reached the completed Issue without reopening it")
}

func workBoundaryIssue(t *testing.T, f *corefixture.Fixture, p *corefixture.Process) (core.SessionBinding, string) {
	t.Helper()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	m := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("work-boundary"))
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("work-boundary", []string{m.MessageID}, f.Dir))
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, m.MessageID, "issue", issue.OwnerID)
	return issue, corefixture.RoleToken(t, f, issue)
}

func TestTicketReportCommitCrash(t *testing.T) {
	for _, stage := range []string{"report_before_notification", "report_after_commit"} {
		t.Run(stage, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			f := corefixture.New(t)
			f.ConfigureExecution(boundary.URL)
			gate := t.TempDir()
			p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			issue, token := workBoundaryIssue(t, f, p)
			create := corefixture.TicketInput(f.Dir, "create")
			create.Start = true
			work := corefixture.RoleWork[core.WorkReceipt](t, p, token, "create_ticket", create)
			binding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
			ticket := corefixture.RoleToken(t, f, binding)
			corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
			r := core.ReportRequest{OperationID: "crash-report", Kind: "ready", Summary: "Verified before crash", GoalRevision: work.SessionBinding.StartGoalRevision}
			req, err := corefixture.NewMCPToolRequest(t.Context(), p.Endpoint, ticket, "submit_report", r)
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				response, err := http.DefaultClient.Do(req)
				if err == nil {
					_ = response.Body.Close()
				}
				done <- err
			}()
			waitWorkGate(t, gate, stage)
			p.Stop(t, true)
			require.Error(t, <-done)
			p = f.Start()
			expected := 0
			if stage == "report_after_commit" {
				expected = 1
			}
			before := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID).Reports
			require.Len(t, before, expected)
			require.Len(t, corefixture.WorkEvents(t, p, "report_submitted"), expected)
			roleClient := startRoleMCP(t, f, binding)
			saved := mcpWork[core.Report](t, roleClient, "submit_report", r)
			require.Equal(t, "mass-i1-t1-r1", saved.ID)
			if expected == 1 {
				require.Equal(t, before[0].EventID, saved.EventID)
			}
			require.Equal(t, saved, mcpWork[core.Report](t, roleClient, "submit_report", r))
			require.Equal(t, []core.Report{saved}, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID).Reports)
			require.Len(t, corefixture.WorkEvents(t, p, "report_submitted"), 1)
			require.Equal(t, issue.OwnerID, corefixture.WaitWorkEvent(t, p, saved.EventID, "sent").Recipient.IssueID)
			t.Logf("%s restart had %d Reports and %d notifications before replay; exactly one of each after", stage, expected, expected)
		})
	}
}

func waitWorkGate(t *testing.T, dir, stage string) {
	t.Helper()
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, stage)); return err == nil }, 10*time.Second, 20*time.Millisecond)
}

func TestTicketCompleteFencesUnclaimedStart(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	gate := t.TempDir()
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE=ticket_before_claim", "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "release") })
	_, token := workBoundaryIssue(t, f, p)
	create := corefixture.TicketInput(f.Dir, "create-active")
	create.Start = true
	work := corefixture.RoleWork[core.WorkReceipt](t, p, token, "create_ticket", create)
	waitWorkGate(t, gate, "ticket_before_claim")
	updated := corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_update_requirements", core.UpdateRequirementsRequest{
		OperationID: "update-before-claim", TicketID: work.Ticket.ID, ExpectedRevision: work.Ticket.Revision,
		Goal: "An update before the first Ticket Session claim", NotifyTicketSession: true,
	})
	complete := core.CompleteTicketRequest{TicketID: work.Ticket.ID, CompleteRequest: acceptance("complete", updated.Ticket.Revision, "already-verified.txt")}
	done := corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_complete", complete)
	require.Nil(t, done.SessionBinding.Stop)
	require.Equal(t, "revoked", done.SessionBinding.State)
	corefixture.WriteFile(t, filepath.Join(gate, "release"), "release")
	require.Empty(t, corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "superseded").SentAt)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, updated.NotificationEventID, "superseded").SentAt)
	p.Stop(t, false)
	p = f.Start()
	require.Empty(t, corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "superseded").SentAt)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, updated.NotificationEventID, "superseded").SentAt)
	require.Equal(t, done.SessionBinding.ID, corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "revoked").ID)
	t.Log("prepared but unclaimed startup and requirements update remained superseded on restart, with no native input attempt or stop request")
}

func TestTicketStopDispatchCrashStaysUnknown(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	gate := t.TempDir()
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE=stop_before_rpc", "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "release") })
	_, token := workBoundaryIssue(t, f, p)
	create := corefixture.TicketInput(f.Dir, "create-stop")
	create.Start = true
	work := corefixture.RoleWork[core.WorkReceipt](t, p, token, "create_ticket", create)
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	complete := core.CompleteTicketRequest{TicketID: work.Ticket.ID, CompleteRequest: acceptance("complete-stop", work.Ticket.Revision, "verified.txt")}
	receipt := corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_complete", complete)
	require.Equal(t, "requested", receipt.SessionBinding.Stop.Status)
	waitWorkGate(t, gate, "stop_before_rpc")
	require.Equal(t, "dispatching", corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+work.SessionBinding.ID).Stop.Status)
	p.Stop(t, true)
	p = f.Start()
	stop := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+work.SessionBinding.ID).Stop
	require.Equal(t, "unknown", stop.Status)
	require.Equal(t, "unknown", stop.WorkState)
	require.Equal(t, "core_stopped_before_stop_settlement", stop.ObservationGap)
	require.Nil(t, stop.Receipt)
	status, body := corefixture.RequestMCPTool(t, p.Endpoint, "ticket_complete", token, complete)
	errorCode(t, status, body, http.StatusConflict, "conflict")
	require.Equal(t, receipt.Ticket, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+receipt.Ticket.ID))
	require.Equal(t, stop, corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+work.SessionBinding.ID).Stop)
	t.Log("restart retained the Ticket acceptance and the original unresolved stop")
}
