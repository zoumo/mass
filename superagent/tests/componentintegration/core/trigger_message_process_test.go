package core_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestSharedTriggerIdentityContract(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	const path = "/apis/core/v1/trigger-messages"
	message := corefixture.TriggerInput("native-id")
	message.Message.ThreadID = "unregistered/Thread%2F入口"
	identity := delivery.Source{Source: "unregistered", AccountID: "account-a"}

	for _, tc := range []struct {
		name, token, code string
		identity          delivery.Source
		status            int
	}{
		{"missing token", "", "unauthorized", identity, http.StatusUnauthorized},
		{"wrong token", strings.Repeat("w", 48), "unauthorized", identity, http.StatusUnauthorized},
		{"missing headers", f.Token, "invalid_argument", delivery.Source{}, http.StatusBadRequest},
		{"missing account", f.Token, "invalid_argument", delivery.Source{Source: identity.Source}, http.StatusBadRequest},
		{"missing source", f.Token, "invalid_argument", delivery.Source{AccountID: identity.AccountID}, http.StatusBadRequest},
		{"invalid source", f.Token, "invalid_argument", delivery.Source{Source: "bad/source", AccountID: identity.AccountID}, http.StatusBadRequest},
		{"invalid account", f.Token, "invalid_argument", delivery.Source{Source: identity.Source, AccountID: "bad,account"}, http.StatusBadRequest},
		{"reserved source", f.Token, "forbidden", delivery.Source{Source: "core:scheduled-task", AccountID: identity.AccountID}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := corefixture.Request(t, http.MethodPost, p.Endpoint, path, tc.token, message, tc.identity)
			errorCode(t, status, raw, tc.status, tc.code)
			status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, path+"?sourceMessageId=native-id", tc.token, nil, tc.identity)
			errorCode(t, status, raw, tc.status, tc.code)
		})
	}

	receipts := make(map[delivery.Source]model.Receipt)
	for _, source := range []string{"unregistered", "another-source"} {
		for _, account := range []string{"account-a", "account-b"} {
			identity := delivery.Source{Source: source, AccountID: account}
			status, raw := corefixture.Request(t, http.MethodPost, p.Endpoint, path, f.Token, message, identity)
			require.Equal(t, http.StatusOK, status, string(raw))
			var receipt model.Receipt
			require.NoError(t, json.Unmarshal(raw, &receipt))
			require.False(t, receipt.Duplicate)
			require.Equal(t, message.Message.ThreadID, receipt.ThreadID)
			for _, earlier := range receipts {
				require.NotEqual(t, earlier.MessageID, receipt.MessageID)
			}
			receipts[identity] = receipt
		}
	}
	p.Stop(t, false)
	p = f.Start()
	for identity, original := range receipts {
		status, raw := corefixture.Request(t, http.MethodGet, p.Endpoint, path+"?sourceMessageId=native-id", f.Token, nil, identity)
		require.Equal(t, http.StatusOK, status, string(raw))
		var receipt model.Receipt
		require.NoError(t, json.Unmarshal(raw, &receipt))
		require.Equal(t, original, receipt)
	}
	require.Len(t, corefixture.Page(t, p, "threads").Items, 1)
	require.Len(t, corefixture.Page(t, p, "trigger-messages").Items, 4)
}

func TestStructuredTriggerMessageProcess(t *testing.T) {
	t.Parallel()
	f := corefixture.New(t)
	const thread = "opaque/Case%2f:入口"
	const ingress = "/apis/core/v1/trigger-messages"
	identity := func(source string) delivery.Source {
		return delivery.Source{Source: source, AccountID: source + "-account"}
	}
	config := f.ExecutionWithUnavailableMassd()
	p := f.Start()
	newInput := func(op, id string, blocks ...events.ContentBlock) model.SubmitTriggerMessageRequest {
		return model.SubmitTriggerMessageRequest{OperationID: op, Message: model.TriggerMessage{
			RoutingPolicy: "direct", SourceMessageID: id, ThreadID: thread, Content: blocks,
		}}
	}
	submit := func(source string, input model.SubmitTriggerMessageRequest) model.Receipt {
		t.Helper()
		status, data := corefixture.Request(t, http.MethodPost, p.Endpoint, ingress, f.Token, input, identity(source))
		require.Equal(t, http.StatusOK, status, string(data))
		var receipt model.Receipt
		require.NoError(t, json.Unmarshal(data, &receipt))
		return receipt
	}
	reject := func(source string, input any, status int, code string) {
		t.Helper()
		got, data := corefixture.Request(t, http.MethodPost, p.Endpoint, ingress, f.Token, input, identity(source))
		errorCode(t, got, data, status, code)
	}
	attachment := events.ContentBlock{ResourceLink: &events.ContentBlockResourceLink{URI: "file:///logs/checks.log", Name: "checks.log"}}
	firstInput := newInput("first", "shared-id", events.Text("Review https://github.example/org/repo/pull/42#comment"), attachment)
	firstInput.Message.Meta = json.RawMessage(`{"addressed":"group","source":"dws","replyTarget":{"where":7}}`)
	secondInput := newInput("second", "shared-id", events.Text("Another account observed the same Thread."))
	largeInput := newInput("large", "large-id", events.Text(strings.Repeat("long ", 700)), attachment)
	first := submit("custom", firstInput)
	second := submit("github", secondInput)
	large := submit("antcode", largeInput)
	require.NotEqual(t, first.MessageID, second.MessageID)
	for _, receipt := range []model.Receipt{first, second, large} {
		require.Equal(t, thread, receipt.ThreadID)
		require.NotEmpty(t, receipt.EventID)
	}

	replay := firstInput
	replay.OperationID = "replayed"
	replay.Message.Meta = json.RawMessage(`{"addressed":"direct"}`)
	replayed := submit("custom", replay)
	require.True(t, replayed.Duplicate)
	replayed.Duplicate = false
	require.Equal(t, first, replayed)
	replay.Message.Content = []events.ContentBlock{attachment, firstInput.Message.Content[0]}
	reject("custom", replay, http.StatusConflict, "conflict")
	changedThread := newInput("second", "repeat-dws-id", events.Text("test"))
	submit("dws", changedThread)
	changedThread.Message.ThreadID = "opaque/another"
	reject("dws", changedThread, http.StatusConflict, "conflict")
	for _, invalid := range []string{
		`{"operationId":"o","message":{"sourceMessageId":"m","threadId":"x","content":[]}}`,
		`{"operationId":"o","message":{"sourceMessageId":"m","threadId":"x","content":[{"type":"resource_link","uri":"file:///log"}]}}`,
		`{"operationId":"o","message":{"sourceMessageId":"m","threadId":"x","content":[{"type":"text","text":"ok","group":true}]}}`,
		`{"operationId":"o","message":{"sourceMessageId":"m","threadId":"x","content":[{"type":"text","text":"ok","annotations":{"extra":true}}]}}`,
		`{"operationId":"o","message":{"sourceMessageId":"m","threadId":"x","content":[{"type":"resource","resource":{"uri":"file:///log","text":"ok","extra":true}}]}}`,
		`{"operationId":"o","message":{"sourceMessageId":"m","threadId":"x","content":[{"type":"resource_link","uri":"file:///log","name":"log","icons":[{"src":"file:///icon","extra":true}]}]}}`,
		`{"operationId":"o","message":{"sourceMessageId":"m","threadId":"x","content":[{"type":"text","text":"ok"}],"_meta":null}}`,
		`{"operationId":"o","message":{"sourceMessageId":"m","threadId":"x","content":[{"type":"text","text":"ok"}],"source":"spoofed"}}`,
	} {
		reject("custom", json.RawMessage(invalid), http.StatusBadRequest, "invalid_argument")
	}
	stored := corefixture.ReadRecord[model.Message](t, p, "trigger-messages/"+first.MessageID)
	require.Equal(t, "custom", stored.Source)
	require.Equal(t, "custom-account", stored.AccountID)
	require.JSONEq(t, string(firstInput.Message.Meta), string(stored.TriggerMeta))
	require.Len(t, corefixture.Page(t, p, "threads").Items, 1)
	require.Len(t, corefixture.Page(t, p, "trigger-messages").Items, 4)
	require.Len(t, corefixture.RoutingEvents(t, p, first.MessageID), 1)

	// Restore the MASS endpoint so the first three committed events enter the
	// same selection window through the same Router binding.
	p.Stop(t, false)
	boundary := corefixture.NewRouteBoundary(t)
	f.SwitchMassd(config, boundary.URL)
	p = f.Start()
	lookup := ingress + "?sourceMessageId=" + url.QueryEscape(firstInput.Message.SourceMessageID)
	status, raw := corefixture.Request(t, http.MethodGet, p.Endpoint, lookup, f.Token, nil, identity("custom"))
	require.Equal(t, http.StatusOK, status, string(raw))
	var readback model.Receipt
	require.NoError(t, json.Unmarshal(raw, &readback))
	require.Equal(t, first, readback)
	require.NotContains(t, string(raw), `"content"`)
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, lookup, f.Token, nil, identity("github"))
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NoError(t, json.Unmarshal(raw, &readback))
	require.Equal(t, second, readback)
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, lookup, f.Token, nil, identity("dws"))
	errorCode(t, status, raw, http.StatusNotFound, "not_found")
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, lookup, "", nil)
	errorCode(t, status, raw, http.StatusUnauthorized, "unauthorized")
	status, raw = corefixture.Request(t, http.MethodHead, p.Endpoint, lookup, f.Token, nil, identity("custom"))
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, raw)
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, lookup+"&view=router", "", nil)
	errorCode(t, status, raw, http.StatusBadRequest, "invalid_argument")
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, ingress+"?sourceMessageId=%zz", "", nil)
	errorCode(t, status, raw, http.StatusBadRequest, "invalid_argument")
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, ingress+"/"+first.MessageID, "", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NotContains(t, string(raw), `"inReplyToOutboxId"`)
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, ingress+"?view=router&messageId="+first.MessageID, "", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var routedPage model.Page
	require.NoError(t, json.Unmarshal(raw, &routedPage))
	require.Len(t, routedPage.Items, 1)
	require.Contains(t, string(routedPage.Items[0]), first.MessageID)
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	routerToken := corefixture.RoleToken(t, f, router)
	for _, receipt := range []model.Receipt{first, second, large} {
		corefixture.WaitRouteStatus(t, p, receipt.EventID, "sent")
	}
	inputWithEvent := func(session, eventID string) runtime.Input {
		t.Helper()
		boundary.Driver.Mu.Lock()
		defer boundary.Driver.Mu.Unlock()
		for _, input := range boundary.Driver.Inputs[boundary.NativeID(t, session)] {
			if strings.Contains(input.Content[0].Text.Text, `"event_id":"`+eventID+`"`) {
				return input
			}
		}
		t.Fatalf("Session %s did not receive event %s", session, eventID)
		return runtime.Input{}
	}
	batch := inputWithEvent(router.SessionID, first.EventID)
	require.Len(t, batch.Content, 1)
	batchText := batch.Content[0].Text.Text
	batchEvents := decodeInternalBatch(t, nativeSubmitCall{text: batchText})
	require.GreaterOrEqual(t, len(batchEvents), 3)
	for index, receipt := range []model.Receipt{first, second, large} {
		event := batchEvents[index]
		require.Equal(t, receipt.EventID, event.ID)
		require.Equal(t, "route_request", event.Kind)
		require.Len(t, event.Refs, 1)
		require.JSONEq(t, fmt.Sprintf(`{"kind":"trigger_message","id":%q}`, receipt.MessageID), string(event.Refs[0]))
	}
	firstBody := "> 来源 · custom\n>\n> " + firstInput.Message.Content[0].Text.Text + "\n> " + attachment.ResourceLink.URI + "\n"
	require.Contains(t, batchText, "\n## 消息 1\n\n"+firstBody)
	require.Contains(t, batchText, "\n## 消息 2\n\n> 来源 · github\n>\n> "+secondInput.Message.Content[0].Text.Text+"\n")
	require.NotContains(t, batchText, "\n## 消息 3\n")
	require.NotContains(t, batchText, `"messageContent":`)
	require.NotContains(t, batchText, `"attachments":`)
	require.NotContains(t, batchText, "replyTarget")
	require.NotContains(t, batchText, `"checkReplyRequired":`)
	routed := corefixture.Decide(t, p, routerToken, corefixture.NewRoute("first-issue", f.Dir, first))
	issueID := routed.Targets[0].IssueID
	issue := corefixture.WaitBinding(t, p, "issue", issueID, "ready")
	issueToken := corefixture.RoleToken(t, f, issue)
	routedID := corefixture.WaitDelivered(t, p, first.MessageID, "issue", issueID)
	issueInput := inputWithEvent(issue.SessionID, routedID)
	require.Len(t, issueInput.Content, 1)
	issueText := issueInput.Content[0].Text.Text
	issueEvent := decodeInternalBatch(t, nativeSubmitCall{text: issueText}, routedID)[0]
	require.Equal(t, "routed_message", issueEvent.Kind)
	require.Len(t, issueEvent.Refs, 1)
	require.JSONEq(t, fmt.Sprintf(`{"kind":"trigger_message","id":%q}`, first.MessageID), string(issueEvent.Refs[0]))
	require.Contains(t, issueText, "\n## 消息 1\n\n"+firstBody)
	ordinary := corefixture.RoleWork[model.Message](t, p, issueToken, "get_trigger_message", map[string]string{"messageId": first.MessageID})
	require.Equal(t, firstInput.Message.Content, ordinary.Content)
	require.Empty(t, ordinary.TriggerMeta)
	full := corefixture.RoleWork[model.Message](t, p, routerToken, "get_trigger_message", map[string]string{"messageId": large.MessageID})
	require.Equal(t, largeInput.Message.Content, full.Content)
	status, body := corefixture.RequestMCPTool(t, p.Endpoint, "get_trigger_message", issueToken, map[string]string{"messageId": large.MessageID})
	errorCode(t, status, body, http.StatusNotFound, "not_found")

	follow := submit("dws", newInput("follow", "after-subscription", events.Text("A follow-on request.")))
	routeDelivery := corefixture.WaitRouteStatus(t, p, follow.EventID, "sent")
	require.Equal(t, issueID, routeDelivery.Recipient.IssueID)
	returned := corefixture.RoleCall(t, p, issueToken, "decline_trigger_message", routing.DeclineMessageRequest{EventID: follow.EventID, Reason: "needs reassignment"})
	returnedID := readReturnID(t, returned)
	corefixture.WaitRouteStatus(t, p, returnedID, "sent")
	returnedBatch := inputWithEvent(router.SessionID, returnedID)
	require.Len(t, returnedBatch.Content, 1)
	returnedText := returnedBatch.Content[0].Text.Text
	returnedEvent := decodeInternalBatch(t, nativeSubmitCall{text: returnedText}, returnedID)[0]
	require.Contains(t, returnedText, returnedID)
	require.Contains(t, returnedText, "\n## 消息 1\n\n> 来源 · dws\n>\n> A follow-on request.\n")
	require.Len(t, returnedEvent.Refs, 2)
	require.JSONEq(t, fmt.Sprintf(`{"kind":"trigger_message","id":%q}`, follow.MessageID), string(returnedEvent.Refs[0]))
	require.JSONEq(t, fmt.Sprintf(`{"kind":"internal_event","id":%q}`, follow.EventID), string(returnedEvent.Refs[1]))
	secondRoute := corefixture.NewRoute("second-issue", f.Dir, follow)
	secondRoute.RequestEventIDs[follow.MessageID] = returnedID
	secondIssueID := corefixture.Decide(t, p, routerToken, secondRoute).Targets[0].IssueID
	corefixture.WaitDelivered(t, p, follow.MessageID, "issue", secondIssueID)
	multi := submit("antcode", newInput("multi", "multiple-subscriptions", events.Text("Multiple candidate Issues.")))
	corefixture.WaitDelivered(t, p, multi.MessageID, "issue", issueID)
	corefixture.WaitDelivered(t, p, multi.MessageID, "issue", secondIssueID)
	require.Len(t, corefixture.RoutingEvents(t, p, multi.MessageID), 2)
	t.Log("Core preserved typed blocks on readback and delivered Markdown to Sessions across distinct Trigger sources")
}
