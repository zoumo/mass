package corefixture

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
)

const (
	ScheduledTaskPast  = "2020-01-02T08:00:00.012+08:00"
	ScheduledTaskLater = "2090-01-02T08:00:00.012+08:00"
)

func ScheduledTaskInput(op, runAt string) scheduledtask.CreateScheduledTaskRequest {
	return scheduledtask.CreateScheduledTaskRequest{
		OperationID: op,
		Schedule:    scheduledtask.ScheduledTaskSchedule{Type: "once", RunAt: runAt},
		Content:     []events.ContentBlock{events.Text("Review the build evidence.")},
	}
}

func ScheduledTaskRevision(op string, task scheduledtask.ScheduledTask) scheduledtask.ScheduledTaskRevision {
	return scheduledtask.ScheduledTaskRevision{OperationID: op, ScheduledTaskID: task.ID, ExpectedRevision: task.Revision}
}

func ScheduledTaskGetArgs(id string) map[string]string {
	return map[string]string{"scheduledTaskId": id}
}

func WaitScheduledTask(t *testing.T, p *Process, token, id, status string) scheduledtask.ScheduledTask {
	t.Helper()
	var task scheduledtask.ScheduledTask
	require.Eventually(t, func() bool {
		task = RoleWork[scheduledtask.ScheduledTask](t, p, token, "get_scheduled_task", ScheduledTaskGetArgs(id))
		return task.Status == status
	}, 6*time.Second, 25*time.Millisecond, "ScheduledTask %s should be %s", id, status)
	return task
}
