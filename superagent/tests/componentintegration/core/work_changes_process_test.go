package core_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

type ticketDetail struct {
	core.Ticket
	LatestRequirementsNotification *corefixture.WorkEventRecord `json:"latestRequirementsNotification"`
	TicketSession                  struct {
		SessionBindingID string `json:"sessionBindingId"`
		State            string `json:"state"`
		ObservedAt       string `json:"observedAt"`
	} `json:"ticketSession"`
}

func blockers(t *testing.T, issue *roleMCPClient, ticket core.Ticket, op string, add ...core.BlockerInput) core.Ticket {
	t.Helper()
	return mcpWork[core.WorkReceipt](t, issue, "ticket_update_blockers", core.UpdateBlockersRequest{
		OperationID: op, TicketID: ticket.ID, ExpectedRevision: ticket.Revision, Add: add,
	}).Ticket
}

func TestTicketBlockersAndRequirementsThroughNativeEvent(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	issueBinding, source := nativeWorkIssue(t, f, p, peer, router, "changes-main")
	foreignBinding, _ := nativeWorkIssue(t, f, p, peer, router, "changes-foreign")
	issue, foreign := startRoleMCP(t, f, issueBinding), startRoleMCP(t, f, foreignBinding)
	token := corefixture.RoleToken(t, f, issueBinding)
	create := func(c *roleMCPClient, op string) core.Ticket {
		return mcpWork[core.WorkReceipt](t, c, "create_ticket", corefixture.TicketInput(f.Dir, op)).Ticket
	}
	a, b, c := create(issue, "a"), create(issue, "b"), create(issue, "c")
	other := create(foreign, "foreign")
	start := mcpWork[core.WorkReceipt](t, issue, "start_ticket", corefixture.StartRequest("start-a", a))
	require.Equal(t, a.RequirementsRevision, start.SessionBinding.StartGoalRevision)
	ticketBinding := corefixture.WaitBinding(t, p, "ticket", start.SessionBinding.ID, "ready")
	ticket := startRoleMCP(t, f, ticketBinding)
	native := peer.next(t, "turn/start")
	require.Equal(t, ticketBinding.SessionID, native.session)
	startEvent := decodeInternalBatch(t, native, start.SessionBinding.StartEventID)[0]
	require.Equal(t, "ticket_session_started", startEvent.Kind)
	require.Empty(t, startEvent.Refs)
	native.accept()
	corefixture.WaitWorkEvent(t, p, start.SessionBinding.StartEventID, "sent")
	a = start.Ticket
	a = blockers(t, issue, a, "block-a", corefixture.Human("Verify logs"), corefixture.Dependency(b), corefixture.Human("Get approval"))
	c = blockers(t, issue, c, "block-c", corefixture.Human("Confirm handoff"), corefixture.Dependency(a))
	require.Equal(t, 1, a.RequirementsRevision)
	require.Equal(t, "blocked", a.Status)
	require.Len(t, a.Blockers, 3)

	for _, invalid := range []struct {
		code   string
		target core.Ticket
	}{
		{"not_found", other},
		{"not_found", core.Ticket{ID: "ticket_missing"}},
		{"invalid_argument", b},
		{"conflict", a}, // B → A → B
		{"conflict", c}, // B → C → A → B
	} {
		r := core.UpdateBlockersRequest{
			OperationID: "bad-" + invalid.target.ID, TicketID: b.ID, ExpectedRevision: b.Revision,
			Add: []core.BlockerInput{corefixture.Human("Roll this back"), corefixture.Dependency(invalid.target)},
		}
		mcpWorkError(t, issue, "ticket_update_blockers", invalid.code, r)
		require.Equal(t, b, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+b.ID))
	}
	mcpWorkError(t, foreign, "get_ticket", "not_found", map[string]string{"ticketId": a.ID})
	premature := core.UpdateRequirementsRequest{
		OperationID: "premature", TicketID: b.ID, ExpectedRevision: b.Revision, Goal: "Pending update", NotifyTicketSession: true,
	}
	mcpWorkError(t, issue, "ticket_update_requirements", "failed_precondition", premature)
	require.Equal(t, b, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+b.ID))
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_session_update"))

	require.Eventually(t, func() bool {
		detail := corefixture.ReadRecord[ticketDetail](t, p, "tickets/"+a.ID)
		return detail.Status == "blocked" && detail.TicketSession.SessionBindingID == start.SessionBinding.ID &&
			detail.TicketSession.State == "running" && detail.TicketSession.ObservedAt != ""
	}, 7*time.Second, 20*time.Millisecond)

	release := core.UpdateBlockersRequest{
		OperationID: "one-blocker", TicketID: a.ID, ExpectedRevision: a.Revision, Resolve: []core.BlockerResolution{{BlockerID: a.Blockers[0].ID, Reason: "The logs were reviewed", MessageID: source.MessageID}},
	}
	prior := a
	a = mcpWork[core.WorkReceipt](t, issue, "ticket_update_blockers", release).Ticket
	require.Equal(t, prior.Blockers[1:], a.Blockers)
	require.Len(t, a.ResolvedBlockers, 1)
	require.Equal(t, release.Resolve[0], a.ResolvedBlockers[0].Resolution.BlockerResolution)
	require.NotEmpty(t, a.ResolvedBlockers[0].Resolution.At)
	stale := release
	stale.ExpectedRevision = a.Revision
	stale.OperationID = "already-resolved"
	mcpWorkError(t, issue, "ticket_update_blockers", "not_found", stale)
	require.Equal(t, "blocked", a.Status)
	require.Equal(t, start.SessionBinding.ID, a.CurrentSessionBindingID)
	require.Equal(t, prior.RequirementsRevision, a.RequirementsRevision)
	mcpWorkError(t, issue, "start_ticket", "conflict", core.StartTicketRequest{
		OperationID: "duplicate-start-with-resolution", TicketID: a.ID, ExpectedRevision: a.Revision,
		Resolve: []core.BlockerResolution{{BlockerID: a.Blockers[0].ID, Reason: "The logs were reviewed", MessageID: source.MessageID}},
	})
	require.Equal(t, a, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+a.ID))
	structured := corefixture.MarkdownReply(strings.Repeat("日志", 5300))
	context := core.TicketSessionInputRequest{
		OperationID: "background", TicketID: a.ID, ExpectedRevision: a.Revision, Mode: "context_supplement",
		Content: &structured, Materials: []core.Material{{MessageID: source.MessageID}},
	}
	supplement := mcpWork[core.WorkReceipt](t, issue, "ticket_session_input", context)
	mcpWorkError(t, issue, "ticket_session_input", "conflict", context)
	require.Equal(t, a.Revision+1, supplement.Ticket.Revision)
	require.Equal(t, a.Materials, supplement.Ticket.Materials)
	call := peer.next(t, "thread/inject_items")
	require.Equal(t, ticketBinding.SessionID, call.session)
	trimmed := decodeInternalBatch(t, call, supplement.NotificationEventID)[0]
	require.True(t, trimmed.Truncated)
	require.Equal(t, "context_supplement", trimmed.Kind)
	lookup := map[string]string{"event_id": supplement.NotificationEventID}
	full := mcpWork[corefixture.InternalEvent](t, ticket, "get_internal_event", lookup)
	require.Equal(t, context.Content, full.Content)
	require.Nil(t, trimmed.Content)
	require.Empty(t, full.Refs)
	require.JSONEq(t, `{"materials":[{"messageId":"`+source.MessageID+`"}]}`, string(full.Body))
	mcpWorkError(t, foreign, "get_internal_event", "not_found", lookup)
	call.accept()
	corefixture.WaitWorkEvent(t, p, supplement.NotificationEventID, "sent")
	savedsupplement, err := json.Marshal(structured)
	require.NoError(t, err)
	require.JSONEq(t, string(savedsupplement), string(waitInternalEvent(t, f, supplement.NotificationEventID, "sent").Content))
	choices := core.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"**Choose an archive.**","options":[{"id":"recent","label":"Recent"},{"id":"older","label":"Older"}]}`)}
	a = supplement.Ticket
	choiceRequest := core.TicketSessionInputRequest{OperationID: "choices", TicketID: a.ID, ExpectedRevision: a.Revision, Mode: "context_supplement", Content: &choices}
	invalidChoices := choiceRequest
	invalidChoices.Content = &core.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"Choose an archive."}`)}
	mcpWorkError(t, issue, "ticket_session_input", "invalid_argument", invalidChoices)
	choiceReceipt := mcpWork[core.WorkReceipt](t, issue, "ticket_session_input", choiceRequest)
	call = peer.next(t, "thread/inject_items")
	choiceEvent := decodeInternalBatch(t, call, choiceReceipt.NotificationEventID)[0]
	require.Equal(t, &choices, choiceEvent.Content)
	require.Nil(t, readTicketBatchSnapshot(t, call.text))
	require.NotContains(t, call.text, "\n## 消息 ")
	choiceLookup := map[string]string{"event_id": choiceReceipt.NotificationEventID}
	require.Equal(t, &choices, mcpWork[corefixture.InternalEvent](t, ticket, "get_internal_event", choiceLookup).Content)
	call.accept()
	corefixture.WaitWorkEvent(t, p, choiceReceipt.NotificationEventID, "sent")
	savedchoiceReceipt, err := json.Marshal(choices)
	require.NoError(t, err)
	require.JSONEq(t, string(savedchoiceReceipt), string(waitInternalEvent(t, f, choiceReceipt.NotificationEventID, "sent").Content))
	materialsOnly := context
	materialsOnly.OperationID, materialsOnly.Content, materialsOnly.ExpectedRevision = "materials-only", nil, choiceReceipt.Ticket.Revision
	materialsReceipt := mcpWork[core.WorkReceipt](t, issue, "ticket_session_input", materialsOnly)
	call = peer.next(t, "thread/inject_items")
	materialsEvent := decodeInternalBatch(t, call, materialsReceipt.NotificationEventID)[0]
	require.Nil(t, materialsEvent.Content)
	require.JSONEq(t, `{"materials":[{"messageId":"`+source.MessageID+`"}]}`, string(materialsEvent.Body))
	require.Empty(t, materialsEvent.MessageContent)
	require.Nil(t, readTicketBatchSnapshot(t, call.text))
	require.Contains(t, internalBatchJSON(t, call.text), `"inlineMaterials":[1]`)
	require.Contains(t, call.text, "\n## 消息 1\n\n### 材料 1\n\n> 来源 · dws\n>\n> Original input changes-main\n")
	require.Equal(t, []nativeSubmitBlock{{Type: "input_text", Text: call.text}}, call.blocks)
	call.accept()
	require.Empty(t, waitInternalEvent(t, f, materialsReceipt.NotificationEventID, "sent").Content)
	a = materialsReceipt.Ticket
	context.Mode, context.OperationID, context.ExpectedRevision = "continue", "too-early", a.Revision
	mcpWorkError(t, issue, "ticket_session_input", "failed_precondition", context)
	peer.quiet(t, 300*time.Millisecond)

	silent := core.UpdateRequirementsRequest{OperationID: "silent", TicketID: a.ID, ExpectedRevision: a.Revision, Goal: "Read this on the next query."}
	missingRevision := silent
	missingRevision.ExpectedRevision = 0
	mcpWorkError(t, issue, "ticket_update_requirements", "invalid_argument", missingRevision)
	mcpWorkError(t, foreign, "ticket_update_requirements", "not_found", silent)
	mcpWorkError(t, ticket, "update_ticket", "invalid_argument", map[string]any{
		"operationId": silent.OperationID, "expectedRevision": silent.ExpectedRevision, "goal": silent.Goal,
	})
	a = mcpWork[core.WorkReceipt](t, issue, "ticket_update_requirements", silent).Ticket
	require.Equal(t, 2, a.RequirementsRevision)
	unchanged := silent
	unchanged.OperationID, unchanged.ExpectedRevision = "same-goal", a.Revision
	require.Equal(t, a, mcpWork[core.WorkReceipt](t, issue, "ticket_update_requirements", unchanged).Ticket)
	require.Equal(t, a, mcpWork[core.WorkReceipt](t, ticket, "get_ticket", struct{}{}).Ticket)
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_session_update"))
	peer.quiet(t, 300*time.Millisecond)

	complete := core.CompleteTicketRequest{TicketID: b.ID, CompleteRequest: acceptance("complete-b", b.Revision, "verified.txt")}
	completed := mcpWork[core.WorkReceipt](t, issue, "ticket_complete", complete)
	require.Equal(t, "completed", completed.Ticket.Status)
	mcpWorkError(t, issue, "ticket_complete", "conflict", complete)
	facts := dependencyEvents(t, f)
	require.Len(t, facts, 1)
	factInput := peer.next(t, "thread/inject_items")
	require.Equal(t, issueBinding.SessionID, factInput.session)
	fact := decodeInternalBatch(t, factInput, facts[0].ID)[0]
	require.Equal(t, "context_supplement", fact.Kind)
	require.Empty(t, fact.Refs)
	require.JSONEq(t, `{"type":"ticket.dependency_changed","dependencyTicketId":"`+b.ID+`","dependentTicketIds":["`+a.ID+`"],"previousStatus":"pending","status":"completed"}`, string(fact.Body))
	query := map[string]string{"event_id": fact.ID}
	fullFact := mcpWork[corefixture.InternalEvent](t, issue, "get_internal_event", query)
	require.Equal(t, fact, fullFact)
	mcpWorkError(t, foreign, "get_internal_event", "not_found", query)
	factInput.accept()
	require.NotEmpty(t, waitInternalEvent(t, f, fact.ID, "sent").SentAt)
	require.Equal(t, a, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+a.ID))
	require.Equal(t, c, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+c.ID))
	require.Len(t, ticketBindings(t, p), 1)
	peer.quiet(t, 300*time.Millisecond)
	t.Log("dependency completion injected a context fact into Issue; no dependent state change, native stop or follow-on start")

	partial := core.UpdateBlockersRequest{
		OperationID: "remaining-human", TicketID: a.ID, ExpectedRevision: a.Revision,
		Resolve:             []core.BlockerResolution{{BlockerID: a.Blockers[1].ID, Reason: "Approval confirmed"}},
		NotifyTicketSession: true,
	}
	mcpWorkError(t, issue, "ticket_update_blockers", "failed_precondition", partial)
	require.Equal(t, a, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+a.ID))
	partial.NotifyTicketSession = false
	a = mcpWork[core.WorkReceipt](t, issue, "ticket_update_blockers", partial).Ticket
	require.Equal(t, "blocked", a.Status)
	require.Len(t, a.Blockers, 1)
	require.Equal(t, "dependency", a.Blockers[0].Kind)
	blockedStart := corefixture.StartRequest("blocked-start-c", c)
	blockedStart.Resolve = []core.BlockerResolution{{BlockerID: c.Blockers[0].ID, Reason: "Handoff verified"}}
	mcpWorkError(t, issue, "start_ticket", "failed_precondition", blockedStart)
	require.Equal(t, c, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+c.ID))
	resolve := core.UpdateBlockersRequest{
		OperationID: "resolve-dependency", TicketID: a.ID, ExpectedRevision: a.Revision,
		Resolve: []core.BlockerResolution{{BlockerID: a.Blockers[0].ID, Reason: "Verified dependency completion"}},
	}
	mcpWorkError(t, issue, "ticket_update_blockers", "invalid_argument", resolve)
	resolve.UnblockedStatus, resolve.NotifyTicketSession = "active", true
	resolved := mcpWork[core.WorkReceipt](t, issue, "ticket_update_blockers", resolve)
	mcpWorkError(t, issue, "ticket_update_blockers", "conflict", resolve)
	require.Equal(t, "active", resolved.Ticket.Status)
	require.Empty(t, resolved.Ticket.Blockers)
	require.Len(t, resolved.Ticket.ResolvedBlockers, 3)
	require.Equal(t, a.RequirementsRevision, resolved.Ticket.RequirementsRevision)
	resumed := peer.next(t, "turn/start")
	require.Equal(t, ticketBinding.SessionID, resumed.session)
	require.Equal(t, "ticket_session_update", decodeInternalBatch(t, resumed, resolved.NotificationEventID)[0].Kind)
	resumed.accept()
	corefixture.WaitWorkEvent(t, p, resolved.NotificationEventID, "sent")
	a = resolved.Ticket
	continueCard := corefixture.MarkdownReply("**Continue reviewing the archive.**")
	continued := mcpWork[core.WorkReceipt](t, issue, "ticket_session_input", core.TicketSessionInputRequest{
		OperationID: "continue-with-content", TicketID: a.ID, ExpectedRevision: a.Revision, Mode: "continue", Content: &continueCard,
	})
	continuedInput := peer.next(t, "turn/start")
	require.Equal(t, ticketBinding.SessionID, continuedInput.session)
	continuedEvent := decodeInternalBatch(t, continuedInput, continued.NotificationEventID)[0]
	require.Equal(t, &continueCard, continuedEvent.Content)
	require.Equal(t, 1, strings.Count(continuedInput.text, "**Continue reviewing the archive.**"))
	require.Empty(t, continuedEvent.Ticket)
	deliveredTicket := readTicketBatchSnapshot(t, continuedInput.text)
	require.NotNil(t, deliveredTicket)
	require.Equal(t, a.Requirements, deliveredTicket.Requirements)
	require.Equal(t, a.RequirementsRevision, deliveredTicket.RequirementsRevision)
	require.Equal(t, "active", deliveredTicket.Status)
	require.Empty(t, deliveredTicket.Blockers)
	continuedInput.accept()
	corefixture.WaitWorkEvent(t, p, continued.NotificationEventID, "sent")
	a = continued.Ticket

	type updateResult struct {
		req core.UpdateRequirementsRequest
		corefixture.MCPHTTPResult
	}
	results := make(chan updateResult, 2)
	race := make(chan struct{})
	for _, suffix := range []string{"α", "β"} {
		r := core.UpdateRequirementsRequest{
			OperationID: "notify-" + suffix, TicketID: a.ID, ExpectedRevision: a.Revision,
			Goal: strings.Repeat(suffix, 5300), NotifyTicketSession: true,
		}
		req, err := corefixture.NewMCPToolRequest(t.Context(), p.Endpoint, token, "ticket_update_requirements", r)
		require.NoError(t, err)
		go func() {
			<-race
			results <- updateResult{r, corefixture.DoMCPRequest(req)}
		}()
	}
	close(race)
	var winner updateResult
	var accepted, conflicts int
	for range 2 {
		select {
		case result := <-results:
			require.NoError(t, result.Err)
			result.Status, result.Body = corefixture.NormalizeMCPToolResult(t, result.Status, result.Body)
			if result.Status == http.StatusOK {
				winner = result
				accepted++
			} else {
				errorCode(t, result.Status, result.Body, http.StatusConflict, "conflict")
				var conflict struct{ Error core.Error }
				require.NoError(t, json.Unmarshal(result.Body, &conflict))
				require.Equal(t, a.Revision+1, conflict.Error.CurrentRevision)
				conflicts++
			}
		case <-time.After(10 * time.Second):
			t.Fatal("requirements update did not settle")
		}
	}
	require.Equal(t, 1, accepted)
	require.Equal(t, 1, conflicts)
	var updateResponse struct{ Result core.WorkReceipt }
	require.NoError(t, json.Unmarshal(winner.Body, &updateResponse))
	updated := updateResponse.Result
	mcpWorkError(t, issue, "ticket_update_requirements", "conflict", winner.req)
	require.Equal(t, winner.req.Goal, updated.Ticket.Requirements)
	require.Equal(t, a.RequirementsRevision+1, updated.Ticket.RequirementsRevision)
	require.NotEmpty(t, updated.NotificationEventID)
	notice := peer.next(t, "turn/start")
	require.Equal(t, ticketBinding.SessionID, notice.session)
	wire := decodeInternalBatch(t, notice, updated.NotificationEventID)[0]
	require.Equal(t, "ticket_session_update", wire.Kind)
	require.Empty(t, wire.Body)
	require.Empty(t, wire.Refs)
	require.Empty(t, wire.Ticket)
	require.Nil(t, readTicketBatchSnapshot(t, notice.text))
	notice.accept()
	corefixture.WaitWorkEvent(t, p, updated.NotificationEventID, "sent")
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_session_update"), 3)
	view := mcpWork[ticketDetail](t, issue, "get_ticket", map[string]string{"ticketId": a.ID})
	require.Equal(t, updated.Ticket, view.Ticket)
	require.NotNil(t, view.LatestRequirementsNotification)
	require.Equal(t, "sent", view.LatestRequirementsNotification.Status)
	require.Equal(t, updated.Ticket.RequirementsRevision, view.LatestRequirementsNotification.Revision)
	require.Equal(t, updated.Ticket, mcpWork[core.WorkReceipt](t, ticket, "get_ticket", struct{}{}).Ticket)
	t.Log("Concurrent updates at the same Ticket revision committed once, and the Ticket Session read the full goal through get_ticket.")

	a = updated.Ticket
	require.Equal(t, start.SessionBinding.ID, a.CurrentSessionBindingID)
	staleReport := mcpWork[core.Report](t, ticket, "submit_report", core.ReportRequest{
		OperationID: "report-before-goal-update", Kind: "ready", Summary: "Verified the previous goal", GoalRevision: start.SessionBinding.StartGoalRevision,
	})
	staleNotice := peer.next(t, "thread/inject_items")
	staleEvent := decodeInternalBatch(t, staleNotice, staleReport.EventID)[0]
	require.Equal(t, "context_supplement", staleEvent.Kind)
	require.Empty(t, staleEvent.Report)
	require.Empty(t, staleEvent.Ticket)
	readNotifiedReport(t, issue, staleEvent, staleReport, false)
	staleNotice.accept()
	corefixture.WaitWorkEvent(t, p, staleReport.EventID, "sent")
	reportReq := core.ReportRequest{OperationID: "report", Kind: "progress", Summary: "Applied updated requirements", GoalRevision: a.Revision}
	mcpWorkError(t, ticket, "submit_report", "invalid_argument", reportReq)
	reportReq.GoalRevision = a.RequirementsRevision
	report := mcpWork[core.Report](t, ticket, "submit_report", reportReq)
	require.Equal(t, a.RequirementsRevision, report.Revision)
	reportInput := peer.next(t, "turn/start")
	reportEvent := decodeInternalBatch(t, reportInput, report.EventID)[0]
	require.Empty(t, reportEvent.Report)
	require.Empty(t, reportEvent.Ticket)
	require.True(t, reportEvent.Truncated)
	readNotifiedReport(t, issue, reportEvent, report, true)
	reportInput.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitWorkEvent(t, p, report.EventID, "sent")

	rejected := mcpWork[core.WorkReceipt](t, issue, "ticket_update_requirements", core.UpdateRequirementsRequest{
		OperationID: "native-rejection", TicketID: a.ID, ExpectedRevision: a.Revision,
		Goal: "Keep this requirement when delivery fails.", NotifyTicketSession: true,
	})
	rejectedInput := peer.next(t, "turn/start")
	require.Equal(t, ticketBinding.SessionID, rejectedInput.session)
	decodeInternalBatch(t, rejectedInput, rejected.NotificationEventID)
	rejectedInput.answer <- nativeSubmitAnswer{code: -32602, message: "failed to submit turn input: PlanMode"}
	require.Empty(t, corefixture.WaitWorkEvent(t, p, rejected.NotificationEventID, "pending").SentAt)
	observation := corefixture.ReadRecord[ticketDetail](t, p, "tickets/"+a.ID)
	require.Equal(t, []core.Report{staleReport, report}, observation.Reports)
	require.Equal(t, rejected.Ticket, observation.Ticket)
	require.NotNil(t, observation.LatestRequirementsNotification)
	require.Equal(t, rejected.NotificationEventID, observation.LatestRequirementsNotification.ID)
	require.Equal(t, "pending", observation.LatestRequirementsNotification.Status)
	retry := peer.next(t, "turn/start")
	require.Equal(t, rejectedInput.text, retry.text)
	retry.accept()
	corefixture.WaitWorkEvent(t, p, rejected.NotificationEventID, "sent")
	peer.quiet(t, 300*time.Millisecond)
	waiting := blockers(t, issue, rejected.Ticket, "wait-for-confirmation", corefixture.Human("Wait for final confirmation"))
	pending := mcpWork[core.WorkReceipt](t, issue, "ticket_update_blockers", core.UpdateBlockersRequest{
		OperationID: "resolve-and-leave-pending", TicketID: waiting.ID, ExpectedRevision: waiting.Revision, UnblockedStatus: "pending",
		Resolve: []core.BlockerResolution{{BlockerID: waiting.Blockers[0].ID, Reason: "Confirmation received"}},
	})
	require.Equal(t, "pending", pending.Ticket.Status)
	require.Empty(t, pending.Ticket.CurrentSessionBindingID)
	require.Equal(t, "revoked", pending.SessionBinding.State)
	require.Empty(t, pending.NotificationEventID)
	_ = corefixture.WaitObservedStop(t, p, "session-bindings", ticketBinding.ID)
	require.Len(t, ticketBindings(t, p), 1)
	t.Log("an explicit native rejection left the committed requirements readable and kept the update pending")
}

func TestTicketRequirementsCommitCrash(t *testing.T) {
	for _, stage := range []string{"requirements_before_notification", "requirements_after_commit"} {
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
			corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
			r := core.UpdateRequirementsRequest{
				OperationID: "crash-update", TicketID: work.Ticket.ID,
				ExpectedRevision: work.Ticket.Revision, Goal: "Verify the crash-safe requirements", NotifyTicketSession: true,
			}
			req, err := corefixture.NewMCPToolRequest(t.Context(), p.Endpoint, token, "ticket_update_requirements", r)
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				response, err := http.DefaultClient.Do(req)
				if err == nil {
					_, err = io.Copy(io.Discard, response.Body)
					_ = response.Body.Close()
				}
				done <- err
			}()
			waitWorkGate(t, gate, stage)
			p.Stop(t, true)
			require.Error(t, <-done)
			p = f.Start()
			beforeReplay := corefixture.ReadRecord[ticketDetail](t, p, "tickets/"+r.TicketID)
			events := corefixture.WorkEvents(t, p, "ticket_session_update")
			if stage == "requirements_before_notification" {
				require.Equal(t, work.Ticket, beforeReplay.Ticket)
				require.Nil(t, beforeReplay.LatestRequirementsNotification)
				require.Empty(t, events)
			} else {
				require.Equal(t, r.Goal, beforeReplay.Requirements)
				require.Equal(t, work.Ticket.RequirementsRevision+1, beforeReplay.RequirementsRevision)
				require.Len(t, events, 1)
				require.Equal(t, beforeReplay.LatestRequirementsEventID, events[0].ID)
			}
			mcp := startRoleMCP(t, f, issue)
			saved := core.WorkReceipt{Ticket: beforeReplay.Ticket, NotificationEventID: beforeReplay.LatestRequirementsEventID}
			if stage == "requirements_before_notification" {
				saved = mcpWork[core.WorkReceipt](t, mcp, "ticket_update_requirements", r)
			}
			mcpWorkError(t, mcp, "ticket_update_requirements", "conflict", r)
			require.Equal(t, r.Goal, saved.Ticket.Requirements)
			require.Equal(t, work.Ticket.RequirementsRevision+1, saved.Ticket.RequirementsRevision)
			require.Len(t, corefixture.WorkEvents(t, p, "ticket_session_update"), 1)
			require.Equal(t, binding.ID, corefixture.WaitWorkEvent(t, p, saved.NotificationEventID, "sent").Recipient.SessionBindingID)
			t.Logf("%s restart saw %d committed notifications and matching requirements; the committed update delivered one event", stage, len(events))
		})
	}
}

func TestTicketUpdateFencesGoalAndBlockersBeforeRPC(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, operatorFile := corefixture.EventFixture(t, endpoint)
	gate := t.TempDir()
	stage := "ticket_before_rpc"
	release := filepath.Join(gate, "release")
	corefixture.WriteFile(t, release, "")
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, release, "") })
	issue, _ := startReminderIssue(t, f, p, peer)
	work, b, start := startReminderWorker(t, f, p, peer, issue)
	start.accept()
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	ticket := work.Ticket
	for _, change := range []string{"goal", "blocker"} {
		require.NoError(t, os.Remove(release))
		require.NoError(t, os.Remove(filepath.Join(gate, stage)))
		req := core.TicketSessionInputRequest{OperationID: "continue-before-" + change, TicketID: ticket.ID, ExpectedRevision: ticket.Revision, Mode: "continue"}
		queued := mcpWork[core.WorkReceipt](t, issue, "ticket_session_input", req)
		ticket = queued.Ticket
		waitWorkGate(t, gate, stage)
		require.Empty(t, corefixture.WaitWorkEvent(t, p, queued.NotificationEventID, "pending").SentAt)
		if change == "goal" {
			ticket = mcpWork[core.WorkReceipt](t, issue, "ticket_update_requirements", core.UpdateRequirementsRequest{
				OperationID: "new-goal", TicketID: ticket.ID, ExpectedRevision: ticket.Revision, Goal: "An amended goal.",
			}).Ticket
		} else {
			ticket = blockers(t, issue, ticket, "need-more-input", corefixture.Human("Wait for confirmation"))
		}
		corefixture.WriteFile(t, release, "")
		require.Empty(t, corefixture.WaitWorkEvent(t, p, queued.NotificationEventID, "superseded").SentAt)
		peer.quiet(t, 250*time.Millisecond)
		require.Equal(t, b.ID, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID).CurrentSessionBindingID)
	}
	recovery := corefixture.RecoveryFor("replace-blocked-ticket", "replace", b.ID)
	recovery.StopRuntime = true
	released := corefixture.RecoverRoleBinding(t, p, operatorFile, recovery)
	require.Equal(t, "runtime_stopped", released.Close.Method)
	require.Empty(t, released.ReplacementSessionBindingID)
	require.Empty(t, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID).CurrentSessionBindingID)
	require.Equal(t, "blocked", corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID).Status)
	require.Equal(t, "revoked", corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).State)
	require.Len(t, ticketBindings(t, p), 1)
}
