package corefixture

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/pkg/core"
)

const (
	FirstPR      = "https://github.com/example/alpha/pull/42"
	FirstPRAlias = "https://GitHub.COM/Example/Alpha/pull/0042/?utm_source=fixture#discussion_r1234"
	SecondPR     = "https://github.com/example/beta/pull/42"
	InternalPR   = "https://review.example.invalid/code/Repo%2FSDK?change=42&next=a%2fb&utm_source=identity#review%2Fversion"
)

func PRMessage(id, resourceURL, body string) core.SubmitTriggerMessageRequest {
	return core.SubmitTriggerMessageRequest{OperationID: "op-" + id, Message: core.TriggerMessage{
		RoutingPolicy: "direct", SourceMessageID: id, ThreadID: resourceURL, Content: []events.ContentBlock{events.Text(body)},
	}}
}

func AcceptPRMessage(t *testing.T, p *Process, token, source string, input core.SubmitTriggerMessageRequest) core.Receipt {
	t.Helper()
	status, data := Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", token, input, core.Source{Source: source, AccountID: source + "-account"})
	require.Equal(t, http.StatusOK, status, string(data))
	var receipt core.Receipt
	require.NoError(t, json.Unmarshal(data, &receipt))
	return receipt
}

func PRUpdate(operationID string, expectedRevision int, rawURL string) map[string]any {
	return map[string]any{
		"operationId": operationID, "expectedRevision": expectedRevision,
		"pullRequests": map[string][]string{"add": {rawURL}},
	}
}
