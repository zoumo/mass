package corefixture

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

const ChannelOutboxPath = "/apis/core/v1/outbox-messages"

func MarkdownReply(text string) model.StructuredContent {
	data, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		panic(err)
	}
	return model.StructuredContent{Type: "markdown", Data: data}
}

func ReadOutbox(t *testing.T, p *Process, id string) delivery.OutboxItem {
	t.Helper()
	code, data := Request(t, "GET", p.Endpoint, ChannelOutboxPath+"/"+id, "", nil)
	require.Equal(t, 200, code, "%s", data)
	require.NotContains(t, string(data), "attempts")
	var detail delivery.OutboxItem
	require.NoError(t, json.Unmarshal(data, &detail))
	return detail
}

func ListOutbox(t *testing.T, endpoint, token, query string, sources ...delivery.Source) model.Page {
	t.Helper()
	code, data := Request(t, "GET", endpoint, ChannelOutboxPath+"?view=delivery&"+strings.TrimPrefix(query, "?"), token, nil, sources...)
	require.Equal(t, 200, code, "%s", data)
	var result model.Page
	require.NoError(t, json.Unmarshal(data, &result))
	return result
}

func ResultOutbox(t *testing.T, p *Process, token string, req coreserver.OutboxCommand, sources ...delivery.Source) delivery.OutboxItem {
	t.Helper()
	code, data := PatchOutbox(t, p, token, req, sources...)
	require.Equal(t, 200, code, "%s", data)
	var result delivery.OutboxItem
	require.NoError(t, json.Unmarshal(data, &result))
	require.Equal(t, req.OutboxID, result.ID)
	stored := ReadOutbox(t, p, req.OutboxID)
	require.Equal(t, stored.OutboxState, result.OutboxState)
	return stored
}

func PatchOutbox(t *testing.T, p *Process, token string, req coreserver.OutboxCommand, sources ...delivery.Source) (int, []byte) {
	t.Helper()
	body := struct {
		Expected  delivery.OutboxState `json:"expected"`
		Outcome   string               `json:"outcome"`
		TaskID    string               `json:"taskId,omitempty"`
		ErrorCode string               `json:"errorCode,omitempty"`
	}{Expected: req.Expected, Outcome: req.Outcome, TaskID: req.TaskID, ErrorCode: req.ErrorCode}
	return Request(t, http.MethodPatch, p.Endpoint, ChannelOutboxPath+"/"+req.OutboxID, token, body, sources...)
}

func OutboxResult(item delivery.OutboxItem, outcome, code string) coreserver.OutboxCommand {
	r := coreserver.OutboxCommand{OutboxID: item.ID, Expected: item.OutboxState, Outcome: outcome, ErrorCode: code}
	if item.Receipt != nil && item.Status == "pending" {
		r.TaskID = item.Receipt.TaskID
	}
	return r
}
