package corefixture

import (
	"encoding/json"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	FirstPR      = "https://github.com/example/alpha/pull/42"
	FirstPRAlias = "https://GitHub.COM/Example/Alpha/pull/0042/?utm_source=fixture#discussion_r1234"
	SecondPR     = "https://github.com/example/beta/pull/42"
	InternalPR   = "https://review.example.invalid/code/Repo%2FSDK?change=42&next=a%2fb&utm_source=identity#review%2Fversion"
)

func PRMessage(id, resourceURL, body string) model.SubmitTriggerMessageRequest {
	return model.SubmitTriggerMessageRequest{OperationID: "op-" + id, Message: model.TriggerMessage{
		RoutingPolicy: "direct", SourceMessageID: id, ThreadID: resourceURL, Content: []events.ContentBlock{events.Text(body)},
	}}
}

func AcceptPRMessage(t *testing.T, p *Process, token, source string, input model.SubmitTriggerMessageRequest) model.Receipt {
	t.Helper()
	status, data := Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", token, input, delivery.Source{Source: source, AccountID: source + "-account"})
	require.Equal(t, http.StatusOK, status, string(data))
	var receipt model.Receipt
	require.NoError(t, json.Unmarshal(data, &receipt))
	return receipt
}

func PRRegistration(operationID string, urls ...string) map[string]any {
	return map[string]any{"operationId": operationID, "urls": urls}
}
