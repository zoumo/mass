package corefixture

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/pkg/core"
)

const ChannelOutboxPath = "/apis/core/v1/outbox-messages"

func MarkdownReply(text string) core.StructuredContent {
	data, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		panic(err)
	}
	return core.StructuredContent{Type: "markdown", Data: data}
}

func ReadOutbox(t *testing.T, p *Process, id string) core.OutboxItem {
	t.Helper()
	code, data := Request(t, "GET", p.Endpoint, ChannelOutboxPath+"/"+id, "", nil)
	require.Equal(t, 200, code, "%s", data)
	require.NotContains(t, string(data), "attempts")
	var detail core.OutboxItem
	require.NoError(t, json.Unmarshal(data, &detail))
	return detail
}

func ListOutbox(t *testing.T, endpoint, token, query string, sources ...core.Source) core.Page {
	t.Helper()
	code, data := Request(t, "GET", endpoint, ChannelOutboxPath+"?view=delivery&"+strings.TrimPrefix(query, "?"), token, nil, sources...)
	require.Equal(t, 200, code, "%s", data)
	var result core.Page
	require.NoError(t, json.Unmarshal(data, &result))
	return result
}

func ResultOutbox(t *testing.T, p *Process, token string, req core.OutboxCommand, sources ...core.Source) core.OutboxItem {
	t.Helper()
	code, data := PatchOutbox(t, p, token, req, sources...)
	require.Equal(t, 200, code, "%s", data)
	var result core.OutboxItem
	require.NoError(t, json.Unmarshal(data, &result))
	require.Equal(t, req.OutboxID, result.ID)
	stored := ReadOutbox(t, p, req.OutboxID)
	require.Equal(t, stored.OutboxState, result.OutboxState)
	return stored
}

func PatchOutbox(t *testing.T, p *Process, token string, req core.OutboxCommand, sources ...core.Source) (int, []byte) {
	t.Helper()
	body := struct {
		Expected  core.OutboxState `json:"expected"`
		Outcome   string           `json:"outcome"`
		TaskID    string           `json:"taskId,omitempty"`
		ErrorCode string           `json:"errorCode,omitempty"`
	}{Expected: req.Expected, Outcome: req.Outcome, TaskID: req.TaskID, ErrorCode: req.ErrorCode}
	return Request(t, http.MethodPatch, p.Endpoint, ChannelOutboxPath+"/"+req.OutboxID, token, body, sources...)
}

func OutboxResult(item core.OutboxItem, outcome, code string) core.OutboxCommand {
	r := core.OutboxCommand{OutboxID: item.ID, Expected: item.OutboxState, Outcome: outcome, ErrorCode: code}
	if item.Receipt != nil && item.Status == "pending" {
		r.TaskID = item.Receipt.TaskID
	}
	return r
}
