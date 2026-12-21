package core_test

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestScheduledTaskSystemRoutingFollowsActiveSubscriptions(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f, tokenFile := corefixture.EventFixture(t, boundary.URL)
	credential, err := os.ReadFile(tokenFile)
	require.NoError(t, err)
	operator := strings.TrimSpace(string(credential))
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")

	const tasks = "/apis/core/v1/scheduled-tasks"
	status, raw := corefixture.Request(t, http.MethodPost, p.Endpoint, tasks, operator, scheduledtask.CreateScheduledTaskRequest{
		OperationID: "system-followup",
		Schedule: scheduledtask.ScheduledTaskSchedule{
			Type: "once", RunAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
		Content: []events.ContentBlock{events.Text("Check the job status.")},
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
	var task scheduledtask.ScheduledTask
	require.NoError(t, json.Unmarshal(raw, &task))
	require.Nil(t, task.Owner)
	trigger := func(operationID string) model.Receipt {
		t.Helper()
		triggerStatus, triggerBody := corefixture.Request(t, http.MethodPost, p.Endpoint, tasks+"/"+task.ID+"/trigger", operator, map[string]string{"operationId": operationID})
		require.Equal(t, http.StatusOK, triggerStatus, string(triggerBody))
		var receipt model.Receipt
		require.NoError(t, json.Unmarshal(triggerBody, &receipt))
		return receipt
	}

	first := trigger("first")
	require.Equal(t, first.EventID, corefixture.WaitDelivered(t, p, first.MessageID, "router", ""))
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("schedule-system-task", f.Dir, first))
	issueID := route.Targets[0].IssueID
	issue := corefixture.WaitBinding(t, p, "issue", issueID, "ready")
	corefixture.WaitDelivered(t, p, first.MessageID, "issue", issueID)

	second := trigger("second")
	require.Equal(t, first.ThreadID, second.ThreadID)
	require.Equal(t, second.EventID, corefixture.WaitDelivered(t, p, second.MessageID, "issue", issueID))
	require.NotEqual(t, first.MessageID, second.MessageID)

	token := corefixture.RoleToken(t, f, issue)
	blocked := corefixture.RoleWork[issuepkg.Issue](t, p, token, "update_issue_block", issueBlockArgs("wait", 1, corefixture.MarkdownReply("Await confirmation")))
	waiting := trigger("while-blocked")
	require.Equal(t, first.ThreadID, waiting.ThreadID)
	require.Equal(t, waiting.EventID, corefixture.WaitDelivered(t, p, waiting.MessageID, "issue", issueID))
	require.Equal(t, blocked, corefixture.RoleWork[issuepkg.Issue](t, p, token, "get_issue", struct{}{}))
	completed := corefixture.RoleWork[issuepkg.Issue](t, p, token, "complete_issue", corefixture.CompleteIssue("finish", blocked.Revision, second.MessageID))
	require.Equal(t, "completed", completed.Status)
	third := trigger("third")
	require.Equal(t, first.ThreadID, third.ThreadID)
	require.Equal(t, third.EventID, corefixture.WaitDelivered(t, p, third.MessageID, "router", ""))
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, tasks+"/"+task.ID, operator, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var latest scheduledtask.ScheduledTask
	require.NoError(t, json.Unmarshal(raw, &latest))
	require.Equal(t, "active", latest.Status)
	require.Equal(t, task.NextRunAt, latest.NextRunAt)
}
