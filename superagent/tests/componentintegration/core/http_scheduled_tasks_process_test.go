package core_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestScheduledTaskOperatorHTTPAndCLI(t *testing.T) {
	f := corefixture.New(t)
	token := strings.Repeat("O", 48)
	f.SeedToken("admin.token", token)
	p := f.Start()
	const tasks = "/apis/core/v1/scheduled-tasks"
	const messages = "/apis/core/v1/trigger-messages"
	sourceFilter := "source=" + url.QueryEscape("core:scheduled-task")
	call := func(method, path string, body any, want int) []byte {
		t.Helper()
		status, data := corefixture.Request(t, method, p.Endpoint, path, token, body)
		require.Equal(t, want, status, string(data))
		return data
	}
	var task struct {
		ID        string          `json:"id"`
		Owner     json.RawMessage `json:"owner"`
		Status    string          `json:"status"`
		Revision  int             `json:"revision"`
		NextRunAt string          `json:"nextRunAt"`
	}
	create := json.RawMessage(`{"operationId":"create-independent","schedule":{"type":"interval","every":"24h"},"content":[{"type":"text","text":"Check the release."}]}`)
	for _, path := range []string{tasks, messages + "?" + sourceFilter, messages + "?scheduledTaskId=example"} {
		status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, path, f.Token, nil)
		require.Equal(t, http.StatusUnauthorized, status, string(data))
	}
	for _, path := range []string{messages + "?sourceMessageId=example", "/apis/core/v1/outbox-messages?view=delivery"} {
		status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, path, token, nil, corefixture.TriggerSource)
		require.Equal(t, http.StatusUnauthorized, status, string(data))
	}
	status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, messages, "", nil)
	require.Equal(t, http.StatusOK, status, string(data))
	call(http.MethodGet, messages+"?view=router&"+sourceFilter, nil, http.StatusBadRequest)
	call(http.MethodGet, tasks+"?ownerType=issue", nil, http.StatusBadRequest)
	call(http.MethodGet, tasks+"/missing/trigger-messages", nil, http.StatusNotFound)
	require.NoError(t, json.Unmarshal(call(http.MethodPost, tasks, create, http.StatusOK), &task))
	require.Empty(t, task.Owner)
	require.Equal(t, "active", task.Status)
	require.Equal(t, 1, task.Revision)
	require.NotEmpty(t, task.NextRunAt)
	taskPath := tasks + "/" + task.ID
	call(http.MethodHead, tasks, nil, http.StatusOK)
	call(http.MethodHead, taskPath, nil, http.StatusOK)
	call(http.MethodHead, taskPath+"/trigger-messages", nil, http.StatusOK)
	require.JSONEq(t, `{"items":[]}`, string(call(http.MethodGet, tasks+"?ownerType=issue&ownerId=missing", nil, http.StatusOK)))

	trigger := func(operationID string) model.Receipt {
		t.Helper()
		var receipt model.Receipt
		body := map[string]string{"operationId": operationID}
		require.NoError(t, json.Unmarshal(call(http.MethodPost, taskPath+"/trigger", body, http.StatusOK), &receipt))
		return receipt
	}
	first := trigger("first")
	require.NotEmpty(t, first.MessageID)
	require.NotEmpty(t, first.EventID)
	require.False(t, first.Duplicate)
	call(http.MethodGet, "/apis/core/v1/internal-events/"+first.EventID, nil, http.StatusOK)
	var afterTrigger map[string]any
	require.NoError(t, json.Unmarshal(call(http.MethodGet, taskPath, nil, http.StatusOK), &afterTrigger))
	require.Equal(t, task.NextRunAt, afterTrigger["nextRunAt"])

	call(http.MethodPatch, taskPath, json.RawMessage(`{"expectedRevision":1,"status":"paused"}`), http.StatusOK)
	call(http.MethodPost, taskPath+"/trigger", map[string]string{"operationId": "new-while-paused"}, http.StatusConflict)
	call(http.MethodPatch, taskPath, json.RawMessage(`{"expectedRevision":1,"status":"active"}`), http.StatusConflict)
	call(http.MethodPatch, taskPath, json.RawMessage(`{"expectedRevision":2,"status":"active","content":[{"type":"text","text":"Check again."}]}`), http.StatusOK)
	replay := trigger("first")
	require.True(t, replay.Duplicate)
	require.Equal(t, first.MessageID, replay.MessageID)
	require.Equal(t, first.EventID, replay.EventID)

	invokeCLI := func(args ...string) []byte {
		t.Helper()
		args = append([]string{"scheduled-tasks", "--endpoint", p.Endpoint, "--config", f.Config}, args...)
		output, err := corefixture.Command(t.Context(), corefixture.BuildCoreWithGates(t), args...).CombinedOutput()
		require.NoError(t, err, string(output))
		return output
	}
	var cliTrigger model.Receipt
	require.NoError(t, json.Unmarshal(invokeCLI("trigger", task.ID, "--operation-id", "from-cli"), &cliTrigger))
	require.Equal(t, first.ThreadID, cliTrigger.ThreadID)
	require.NotEqual(t, first.MessageID, cliTrigger.MessageID)
	require.Contains(t, string(invokeCLI("get", task.ID)), task.ID)
	require.Contains(t, string(invokeCLI("list")), task.ID)

	nested := taskPath + "/trigger-messages"
	global := messages + "?scheduledTaskId=" + url.QueryEscape(task.ID)
	page := call(http.MethodGet, nested+"?limit=1", nil, http.StatusOK)
	require.JSONEq(t, string(page), string(call(http.MethodGet, global+"&limit=1", nil, http.StatusOK)))
	var history model.Page
	require.NoError(t, json.Unmarshal(page, &history))
	require.Len(t, history.Items, 1)
	require.Contains(t, string(history.Items[0]), "Check the release.")
	require.Contains(t, string(history.Items[0]), `"scheduledTaskId":"`+task.ID+`"`)
	require.NotEmpty(t, history.NextCursor)
	next := call(http.MethodGet, global+"&cursor="+url.QueryEscape(history.NextCursor), nil, http.StatusOK)
	require.Contains(t, string(next), "Check again.")
	require.Contains(t, string(invokeCLI("trigger-messages", task.ID)), "Check again.")
	all := call(http.MethodGet, nested, nil, http.StatusOK)
	require.JSONEq(t, string(all), string(call(http.MethodGet, global+"&"+sourceFilter, nil, http.StatusOK)))
	require.JSONEq(t, string(all), string(call(http.MethodGet, messages+"?"+sourceFilter, nil, http.StatusOK)))

	call(http.MethodDelete, taskPath+"?expectedRevision="+strconv.Itoa(task.Revision+2), nil, http.StatusOK)
	call(http.MethodGet, taskPath, nil, http.StatusNotFound)
	require.JSONEq(t, string(all), string(call(http.MethodGet, nested, nil, http.StatusOK)))
	require.Empty(t, checkStandaloneStackStatus(t, p, "ready", "ready").ScheduledTaskStates)
}

func TestScheduledTaskRequestValidationMatchesOpenAPI(t *testing.T) {
	f := corefixture.New(t)
	token := strings.Repeat("O", 48)
	f.SeedToken("admin.token", token)
	p := f.Start()

	doc := coreserver.OpenAPI()
	const tasks = "/apis/core/v1/scheduled-tasks"
	post := doc.Paths[tasks].Post.RequestBody.Content["application/json"].Schema
	createSchema := doc.Components.Schemas.SchemaFromRef(post.Ref)
	require.Contains(t, createSchema.Required, "content")
	require.Equal(t, "array", createSchema.Properties["content"].Type)
	require.False(t, createSchema.Properties["content"].Nullable)

	patch := doc.Paths[tasks+"/{scheduledTaskId}"].Patch.RequestBody.Content["application/json"].Schema
	patchSchema := doc.Components.Schemas.SchemaFromRef(patch.Ref)
	require.Equal(t, []string{"expectedRevision"}, patchSchema.Required)
	required := make([][]string, 0, len(patchSchema.AnyOf))
	for _, variant := range patchSchema.AnyOf {
		required = append(required, variant.Required)
	}
	require.ElementsMatch(t, [][]string{{"schedule"}, {"content"}, {"status"}}, required)
	for _, field := range []string{"schedule", "content", "status"} {
		require.NotEmpty(t, patchSchema.Properties[field].Type)
		require.False(t, patchSchema.Properties[field].Nullable, "%s", field)
	}

	call := func(t *testing.T, method, path, body string, want int) []byte {
		t.Helper()
		status, data := corefixture.Request(t, method, p.Endpoint, path, token, json.RawMessage(body))
		require.Equal(t, want, status, string(data))
		return data
	}

	t.Run("null create content", func(t *testing.T) {
		call(t, http.MethodPost, tasks, `{"operationId":"create","schedule":{"type":"interval","every":"24h"},"content":null}`, http.StatusBadRequest)
	})
	t.Run("unknown create content field", func(t *testing.T) {
		call(t, http.MethodPost, tasks, `{"operationId":"create","schedule":{"type":"interval","every":"24h"},"content":[{"type":"text","text":"Check the release.","extra":true}]}`, http.StatusBadRequest)
	})
	var task scheduledtask.ScheduledTask
	data := call(t, http.MethodPost, tasks, `{"operationId":"create","schedule":{"type":"interval","every":"24h"},"content":[{"type":"text","text":"Check the release."}]}`, http.StatusOK)
	require.NoError(t, json.Unmarshal(data, &task))
	path := tasks + "/" + task.ID
	for name, body := range map[string]string{
		"empty patch":                 `{"expectedRevision":1}`,
		"null schedule":               `{"expectedRevision":1,"schedule":null,"status":"paused"}`,
		"null content":                `{"expectedRevision":1,"content":null,"status":"paused"}`,
		"null status":                 `{"expectedRevision":1,"status":null,"schedule":{"type":"interval","every":"2h"}}`,
		"unknown field":               `{"expectedRevision":1,"status":"paused","extra":true}`,
		"unknown content field":       `{"expectedRevision":1,"content":[{"type":"text","text":"Check again.","extra":true}]}`,
		"overwritten invalid content": `{"expectedRevision":1,"content":[{"type":"text","text":"Check again.","extra":true}],"content":[{"type":"text","text":"Check again."}]}`,
	} {
		t.Run(name, func(t *testing.T) { call(t, http.MethodPatch, path, body, http.StatusBadRequest) })
	}
	var updated scheduledtask.ScheduledTask
	data = call(t, http.MethodPatch, path, `{"expectedRevision":1,"status":"paused","content":[{"type":"text","text":"Check again."}]}`, http.StatusOK)
	require.NoError(t, json.Unmarshal(data, &updated))
	require.Equal(t, 2, updated.Revision)
	require.Equal(t, "paused", updated.Status)
	require.Len(t, updated.Content, 1)
	require.Equal(t, "Check again.", updated.Content[0].Text.Text)
}
