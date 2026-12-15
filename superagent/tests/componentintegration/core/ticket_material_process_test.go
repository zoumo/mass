package core_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestStructuredTicketMaterialsProcess(t *testing.T) {
	f, boundary := corefixture.New(t), corefixture.NewRouteBoundaryWithRuntime(t, "codex")
	const threadID = "work/structured-material"
	f.ConfigureExecution(boundary.URL)
	boundary.Driver.Mu.Lock()
	boundary.Driver.InjectReceipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}
	boundary.Driver.Mu.Unlock()
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	submitMaterial := func(id string, content ...events.ContentBlock) core.Receipt {
		t.Helper()
		status, body := corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, core.SubmitTriggerMessageRequest{
			OperationID: id,
			Message: core.TriggerMessage{
				SourceMessageID: id, ThreadID: threadID, Content: content,
				Meta: json.RawMessage(`{"diagnostic":"adapter evidence"}`),
			},
		})
		require.Equal(t, http.StatusOK, status, string(body))
		var receipt core.Receipt
		require.NoError(t, json.Unmarshal(body, &receipt))
		return receipt
	}
	attachment := events.ContentBlock{Image: &events.ContentBlockImage{Data: "aA==", MIMEType: "image/png"}}
	webLink := events.ContentBlock{ResourceLink: &events.ContentBlockResourceLink{URI: "https://example.invalid/checks.log", Name: "checks.log"}}
	unsupported := events.ContentBlock{ResourceLink: &events.ContentBlockResourceLink{URI: "https://example.invalid/checks.pdf", Name: "checks.pdf", MIMEType: new("application/pdf")}}
	mixed := []events.ContentBlock{events.Text("Check the attached log."), webLink, attachment, unsupported}
	first := submitMaterial("initial-context", mixed...)
	corefixture.WaitDelivered(t, p, first.MessageID, "router", "")
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("material-issue", f.Dir, first))
	issueID := route.Targets[0].IssueID
	issue := corefixture.WaitBinding(t, p, "issue", issueID, "ready")
	issueToken := corefixture.RoleToken(t, f, issue)
	routedID := corefixture.WaitDelivered(t, p, first.MessageID, "issue", issueID)
	second := submitMaterial("attachment-only", attachment)
	bigContent := []events.ContentBlock{events.Text(strings.Repeat("界", 800)), attachment}
	oversize := submitMaterial("over-budget", bigContent...)
	unlinked := submitMaterial("unlinked", events.Text("For the Issue only."))
	nearLimit := events.Text(strings.Repeat("x", 1970))
	receivedMaterials := []core.Receipt{second, oversize, unlinked}
	var extraMaterials []core.Material
	for i := range 4 {
		extra := submitMaterial("near-limit-"+strconv.Itoa(i), nearLimit)
		receivedMaterials = append(receivedMaterials, extra)
		extraMaterials = append(extraMaterials, core.Material{MessageID: extra.MessageID})
	}
	for _, message := range receivedMaterials {
		corefixture.WaitDelivered(t, p, message.MessageID, "issue", issueID)
	}

	firstMaterial := core.Material{MessageID: first.MessageID}
	secondMaterial := core.Material{MessageID: second.MessageID}
	largeMaterial := core.Material{MessageID: oversize.MessageID}
	create := corefixture.TicketInput(f.Dir, "structured-materials")
	create.Start = true
	create.Materials = append([]core.Material{firstMaterial, largeMaterial, secondMaterial}, extraMaterials...)
	work := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "create_ticket", create)
	ticket := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	ticketToken := corefixture.RoleToken(t, f, ticket)
	received := func(id string) (corefixture.InternalEvent, string, []events.ContentBlock, int) {
		t.Helper()
		corefixture.WaitWorkEvent(t, p, id, "sent")
		boundary.Driver.Mu.Lock()
		defer boundary.Driver.Mu.Unlock()
		for _, input := range boundary.Driver.Inputs[ticket.SessionID] {
			header := input.Content[0].Text.Text
			if strings.Contains(header, `"event_id":"`+id+`"`) {
				require.NotContains(t, header, "adapter evidence")
				return decodeInternalBatch(t, nativeSubmitCall{text: header}, id)[0], header, input.Content[1:], boundary.Driver.Injects[ticket.SessionID]
			}
		}
		t.Fatalf("Ticket Session did not receive event %s", id)
		return corefixture.InternalEvent{}, "", nil, 0
	}
	event, text, blocks, injects := received(work.SessionBinding.StartEventID)
	require.Equal(t, "ticket_session_started", event.Kind)
	require.Empty(t, event.MessageContent)
	require.Empty(t, event.Messages)
	require.Equal(t, []events.ContentBlock{attachment, attachment}, blocks)
	require.Zero(t, injects)
	snapshot := readTicketBatchSnapshot(t, text)
	require.NotNil(t, snapshot)
	require.Equal(t, work.Ticket.RequirementsRevision, snapshot.RequirementsRevision)
	require.Equal(t, work.Ticket.Requirements, snapshot.Requirements)
	require.Equal(t, create.Materials, snapshot.Materials)
	require.Empty(t, event.Ticket)
	require.Contains(t, internalBatchJSON(t, text), `"inlineMaterials":[1,4,5,6]`)
	require.Contains(t, internalBatchJSON(t, text), `"attachments":[{"inputIndex":1,"type":"image","materialIndex":1},{"inputIndex":2,"type":"image","materialIndex":3}]`)
	require.Contains(t, text, "\n### 材料 1\n\n> 来源 · dws\n>\n> Check the attached log.\n> <https://example.invalid/checks.log>\n")
	require.NotContains(t, text, "checks.pdf")
	require.NotContains(t, text, "\n### 材料 2\n")
	require.NotContains(t, text, "\n### 材料 3\n")
	require.NotContains(t, text, "\n### 材料 7\n")

	full := corefixture.RoleWork[core.Message](t, p, ticketToken, "get_trigger_message", map[string]string{"messageId": oversize.MessageID})
	require.Equal(t, bigContent, full.Content)
	require.Equal(t, threadID, full.ThreadID)
	require.Equal(t, "dws", full.Source)
	require.Empty(t, full.TriggerMeta)
	budgetFallback := corefixture.RoleWork[core.Message](t, p, ticketToken, "get_trigger_message", map[string]string{"messageId": extraMaterials[3].MessageID})
	require.Equal(t, []events.ContentBlock{nearLimit}, budgetFallback.Content)
	status, body := corefixture.RequestMCPTool(t, p.Endpoint, "get_trigger_message", ticketToken, map[string]string{"messageId": unlinked.MessageID})
	errorCode(t, status, body, http.StatusNotFound, "not_found")

	continued := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_session_input", core.TicketSessionInputRequest{
		OperationID: "continue", ExpectedRevision: work.Ticket.Revision, TicketID: work.Ticket.ID, Mode: "continue",
	})
	event, text, blocks, injects = received(continued.NotificationEventID)
	require.Equal(t, "ticket_session_update", event.Kind)
	require.Empty(t, event.MessageContent)
	require.Contains(t, internalBatchJSON(t, text), `"inlineMaterials":[1,4,5,6]`)
	require.Equal(t, []events.ContentBlock{attachment, attachment}, blocks)
	require.Zero(t, injects)

	supplement := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_session_input", core.TicketSessionInputRequest{
		OperationID: "supplement", ExpectedRevision: continued.Ticket.Revision, TicketID: work.Ticket.ID,
		Mode: "context_supplement", Materials: []core.Material{secondMaterial, largeMaterial, firstMaterial},
	})
	event, text, blocks, injects = received(supplement.NotificationEventID)
	require.Equal(t, "context_supplement", event.Kind)
	require.Empty(t, event.MessageContent)
	require.Contains(t, internalBatchJSON(t, text), `"inlineMaterials":[3]`)
	require.Contains(t, internalBatchJSON(t, text), `"attachments":[{"inputIndex":1,"type":"image","materialIndex":1},{"inputIndex":2,"type":"image","materialIndex":3}]`)
	require.Contains(t, text, "\n### 材料 3\n")
	require.NotContains(t, text, "\n### 材料 1\n")
	require.NotContains(t, text, "\n### 材料 2\n")
	require.Equal(t, []events.ContentBlock{attachment, attachment}, blocks)
	require.Empty(t, event.Ticket)
	require.Nil(t, readTicketBatchSnapshot(t, text))
	require.Equal(t, 1, injects)

	diagnostic := corefixture.ReadRecord[core.Message](t, p, "trigger-messages/"+second.MessageID)
	require.Equal(t, []events.ContentBlock{attachment}, diagnostic.Content)
	require.JSONEq(t, `{"diagnostic":"adapter evidence"}`, string(diagnostic.TriggerMeta))
	for _, preview := range []struct {
		path, field, id, expected string
	}{
		{"trigger-messages?preview=true", "text", first.MessageID, "Check the attached log."},
		{"trigger-messages?preview=true", "text", second.MessageID, "[image]"},
		{"trigger-messages?view=router&messageId=" + first.MessageID, "text", first.MessageID, "Check the attached log."},
		{"issues/" + issueID + "/activity?view=conversation", "summary", "router_routed/" + routedID, "Check the attached log."},
	} {
		found := false
		for _, raw := range corefixture.Page(t, p, preview.path).Items {
			var item map[string]any
			require.NoError(t, json.Unmarshal(raw, &item))
			if item["id"] == preview.id {
				require.Equal(t, preview.expected, item[preview.field])
				require.NotContains(t, item, "_meta")
				require.NotContains(t, item, "content")
				found = true
			}
		}
		require.True(t, found, "%s in %s", preview.id, preview.path)
	}
	require.Len(t, corefixture.Page(t, p, "tickets?messageId="+second.MessageID).Items, 1)
	require.Empty(t, corefixture.Page(t, p, "tickets?messageId="+unlinked.MessageID).Items)
}
