package core_test

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func listIssueScheduledTasks(t *testing.T, issue *roleMCPClient) []scheduledtask.ScheduledTask {
	t.Helper()
	return mcpWork[struct{ ScheduledTasks []scheduledtask.ScheduledTask }](t, issue, "get_issue", map[string][]string{"include": {"scheduledTasks"}}).ScheduledTasks
}

func scheduledTaskHistory(t *testing.T, p *corefixture.Process, operatorFile, id string) []model.Message {
	t.Helper()
	token, err := coreserver.ReadOperatorToken(operatorFile)
	require.NoError(t, err)
	status, body := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/scheduled-tasks/"+id+"/trigger-messages", token, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var history struct{ Items []model.Message }
	require.NoError(t, json.Unmarshal(body, &history))
	return history.Items
}

func waitScheduledTaskHistory(t *testing.T, p *corefixture.Process, operatorFile, id string, count int) []model.Message {
	t.Helper()
	var history []model.Message
	require.Eventually(t, func() bool {
		history = scheduledTaskHistory(t, p, operatorFile, id)
		return len(history) == count
	}, 6*time.Second, 25*time.Millisecond, "ScheduledTask %s should have %d Trigger Messages", id, count)
	return history
}

func TestScheduledTaskIssueMCPAndNativeDelivery(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, operatorFile := corefixture.EventFixture(t, endpoint)
	clock, advanceClock := processClock(t, f, "SUPERAGENT_TEST_SCHEDULED_TASK_CLOCK")
	receiver, spans := corefixture.OTLPReceiver(t, "")
	p := f.Start(append(corefixture.TraceTestEnv(receiver.URL), clock)...)
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	binding, _ := nativeWorkIssue(t, f, p, peer, router, "scheduled-task-main")
	foreignBinding, _ := nativeWorkIssue(t, f, p, peer, router, "scheduled-task-foreign")
	issue := startRoleMCP(t, f, binding)
	foreign := startRoleMCP(t, f, foreignBinding)
	issueToken := corefixture.RoleToken(t, f, binding)

	issueTools := string(issue.call("tools/list", struct{}{})["result"])
	routerTools := string(router.call("tools/list", struct{}{})["result"])
	for _, name := range []string{"create_scheduled_task", "get_scheduled_task", "update_scheduled_task", "delete_scheduled_task"} {
		require.Contains(t, issueTools, name)
		require.NotContains(t, routerTools, name)
	}
	for _, name := range []string{"schedule_followup", "update_followup", "cancel_followup"} {
		require.NotContains(t, issueTools, name)
	}
	for _, due := range []string{"2090-01-02T08:00:00", "2090-01-02T08:00:00+24:00", "2090-01-02T08:00:00+01:60"} {
		mcpWorkError(t, issue, "create_scheduled_task", "invalid_argument", corefixture.ScheduledTaskInput("invalid-zone", due))
	}
	r := corefixture.ScheduledTaskInput("create", corefixture.ScheduledTaskLater)
	mcpWorkError(t, issue, "create_scheduled_task", "invalid_argument", map[string]any{
		"operationId": r.OperationID, "schedule": r.Schedule, "content": r.Content,
		"owner": map[string]string{"type": "issue", "id": foreignBinding.OwnerID},
	})
	mcpWorkError(t, issue, "create_scheduled_task", "invalid_argument", map[string]any{
		"operationId": r.OperationID, "schedule": r.Schedule, "content": []events.ContentBlock{},
	})
	invalidContent := json.RawMessage(`[{"type":"text","text":"Check again.","extra":true}]`)
	mcpWorkError(t, issue, "create_scheduled_task", "invalid_argument", map[string]any{
		"operationId": r.OperationID, "schedule": r.Schedule, "content": invalidContent,
	})
	mcpWorkError(t, router, "create_scheduled_task", "forbidden", r)

	task := mcpWork[scheduledtask.ScheduledTask](t, issue, "create_scheduled_task", r)
	require.NotEmpty(t, task.ID)
	require.NotNil(t, task.Owner)
	require.Equal(t, "issue", task.Owner.Type)
	require.Equal(t, binding.OwnerID, task.Owner.ID)
	require.Equal(t, "active", task.Status)
	require.Equal(t, 1, task.Revision)
	require.Equal(t, "2090-01-02T00:00:00.012000000Z", task.NextRunAt)
	require.Equal(t, task, mcpWork[scheduledtask.ScheduledTask](t, issue, "create_scheduled_task", r))
	require.Equal(t, task, mcpWork[scheduledtask.ScheduledTask](t, issue, "get_scheduled_task", corefixture.ScheduledTaskGetArgs(task.ID)))
	require.Equal(t, []scheduledtask.ScheduledTask{task}, listIssueScheduledTasks(t, issue))
	changedRequest := r
	changedRequest.Content = []events.ContentBlock{events.Text("Different content under the same operation ID")}
	mcpWorkError(t, issue, "create_scheduled_task", "conflict", changedRequest)
	mcpWorkError(t, foreign, "get_scheduled_task", "not_found", corefixture.ScheduledTaskGetArgs(task.ID))
	mcpWorkError(t, foreign, "delete_scheduled_task", "not_found", corefixture.ScheduledTaskRevision("foreign-delete", task))
	mcpWorkError(t, foreign, "update_scheduled_task", "not_found", map[string]any{
		"operationId": "foreign-update", "scheduledTaskId": task.ID, "expectedRevision": task.Revision, "status": "paused",
	})
	mcpWorkError(t, issue, "update_scheduled_task", "invalid_argument", map[string]any{
		"operationId": "null-update", "scheduledTaskId": task.ID, "expectedRevision": task.Revision,
		"schedule": nil, "status": "paused",
	})
	mcpWorkError(t, issue, "update_scheduled_task", "invalid_argument", map[string]any{
		"operationId": "invalid-content", "scheduledTaskId": task.ID, "expectedRevision": task.Revision, "content": invalidContent,
	})
	require.Empty(t, listIssueScheduledTasks(t, foreign))
	foreignTask := mcpWork[scheduledtask.ScheduledTask](t, foreign, "create_scheduled_task", r)
	require.NotEqual(t, task.ID, foreignTask.ID)

	due := advanceClock(0).Add(time.Minute)
	content := []events.ContentBlock{events.Text("Review the revised build evidence."), events.Text("Read the latest report first.")}
	rescheduled := mcpWork[scheduledtask.ScheduledTask](t, issue, "update_scheduled_task", map[string]any{
		"operationId": "reschedule", "scheduledTaskId": task.ID, "expectedRevision": task.Revision,
		"schedule": scheduledtask.ScheduledTaskSchedule{Type: "once", RunAt: due.Format(time.RFC3339Nano)}, "content": content,
	})
	require.Equal(t, task.ID, rescheduled.ID)
	require.Equal(t, 2, rescheduled.Revision)
	require.Equal(t, content, rescheduled.Content)
	require.Equal(t, 2, mcpWorkError(t, issue, "delete_scheduled_task", "conflict", corefixture.ScheduledTaskRevision("stale-delete", task)).CurrentRevision)
	require.Never(t, func() bool {
		return len(scheduledTaskHistory(t, p, operatorFile, task.ID)) != 0
	}, 350*time.Millisecond, 25*time.Millisecond)
	advanceClock(time.Minute)
	completed := corefixture.WaitScheduledTask(t, p, issueToken, task.ID, "completed")
	require.Empty(t, completed.NextRunAt)
	message := waitScheduledTaskHistory(t, p, operatorFile, task.ID, 1)[0]
	require.Equal(t, "core:scheduled-task", message.Source)
	require.Equal(t, content, message.Content)
	require.Empty(t, message.ReplyTarget)

	advance := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, binding.SessionID), advance.session)
	event := decodeInternalBatch(t, advance, message.EventID)[0]
	require.Equal(t, "routed_message", event.Kind)
	require.JSONEq(t, `{"kind":"trigger_message","id":"`+message.ID+`"}`, string(event.Refs[0]))
	require.Empty(t, event.MessageContent)
	require.Len(t, advance.blocks, 1)
	require.Contains(t, advance.text, `"inline":true`)
	require.Contains(t, advance.text, "> 来源 · core:scheduled-task\n>\n> "+content[0].Text.Text+"\n> "+content[1].Text.Text+"\n")
	require.NotContains(t, advance.text, `"checkReplyRequired"`)
	view := mcpWork[map[string]json.RawMessage](t, issue, "get_trigger_message", map[string]string{"messageId": message.ID})
	require.NotContains(t, view, "scheduledTaskId")
	require.NotContains(t, view, "followup")
	mcpWorkError(t, issue, "reply_trigger_message", "failed_precondition", delivery.ReplyRequest{OperationID: "scheduled-message-reply", MessageID: message.ID, Content: corefixture.MarkdownReply("fixture")})
	advance.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitWorkEvent(t, p, message.EventID, "sent")

	large := corefixture.ScheduledTaskInput("large", corefixture.ScheduledTaskPast)
	large.Content = []events.ContentBlock{events.Text(strings.Repeat("long content ", 300))}
	largeTask := mcpWork[scheduledtask.ScheduledTask](t, issue, "create_scheduled_task", large)
	largeMessage := waitScheduledTaskHistory(t, p, operatorFile, largeTask.ID, 1)[0]
	byReference := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, binding.SessionID), byReference.session)
	event = decodeInternalBatch(t, byReference, largeMessage.EventID)[0]
	require.Empty(t, event.MessageContent)
	require.NotContains(t, byReference.text, `"inline"`)
	require.JSONEq(t, `{"kind":"trigger_message","id":"`+largeMessage.ID+`"}`, string(event.Refs[0]))
	require.Equal(t, large.Content, mcpWork[model.Message](t, issue, "get_trigger_message", map[string]string{"messageId": largeMessage.ID}).Content)
	byReference.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitWorkEvent(t, p, largeMessage.EventID, "sent")

	mcpWorkError(t, issue, "update_scheduled_task", "failed_precondition", map[string]any{
		"operationId": "reopen-task", "scheduledTaskId": completed.ID, "expectedRevision": completed.Revision, "status": "active",
	})
	deleted := mcpWork[map[string]string](t, issue, "delete_scheduled_task", corefixture.ScheduledTaskRevision("delete", completed))
	require.Equal(t, task.ID, deleted["scheduledTaskId"])
	mcpWorkError(t, issue, "get_scheduled_task", "not_found", corefixture.ScheduledTaskGetArgs(task.ID))
	require.Len(t, listIssueScheduledTasks(t, issue), 1)
	require.Equal(t, []model.Message{message}, scheduledTaskHistory(t, p, operatorFile, task.ID))
	require.Empty(t, ticketBindings(t, p))

	taskTraces := observedTraces(t, p, "trigger-messages", message.ID)
	require.Len(t, taskTraces, 1)
	p.Stop(t, false)
	var traced bool
	for _, span := range spans() {
		if span.GetName() == "superagent.scheduled_task.fire" && hex.EncodeToString(span.GetTraceId()) == taskTraces[0].TraceID {
			traced = true
			require.NotEmpty(t, span.GetLinks())
		}
	}
	require.True(t, traced, "trigger admission is traced from the scheduled task revision")
}

func TestScheduledTaskRevisionWinsBeforeFire(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"update", "pause", "delete"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			boundary := corefixture.NewRouteBoundary(t)
			f, operatorFile := corefixture.EventFixture(t, boundary.URL)
			gate := t.TempDir()
			p := f.Start("SUPERAGENT_TEST_GATE_STAGE=scheduled_task_before_fire", "SUPERAGENT_TEST_GATE_DIR="+gate)
			t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "release") })
			_, token := workBoundaryIssue(t, f, p)
			selected := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("past-due", corefixture.ScheduledTaskPast))
			waitWorkGate(t, gate, "scheduled_task_before_fire")
			fields := map[string]any{"operationId": "race-change", "scheduledTaskId": selected.ID, "expectedRevision": selected.Revision}
			switch action {
			case "update":
				fields["schedule"] = scheduledtask.ScheduledTaskSchedule{Type: "once", RunAt: corefixture.ScheduledTaskLater}
				changed := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "update_scheduled_task", fields)
				require.Equal(t, "active", changed.Status)
				require.Equal(t, selected.Revision+1, changed.Revision)
			case "pause":
				fields["status"] = "paused"
				changed := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "update_scheduled_task", fields)
				require.Equal(t, "paused", changed.Status)
			case "delete":
				corefixture.RoleWork[map[string]string](t, p, token, "delete_scheduled_task", fields)
			}
			corefixture.WriteFile(t, filepath.Join(gate, "release"), "release")
			marker := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("next-scan", corefixture.ScheduledTaskPast))
			waitScheduledTaskHistory(t, p, operatorFile, marker.ID, 1)
			require.Empty(t, scheduledTaskHistory(t, p, operatorFile, selected.ID))
		})
	}
}

func TestScheduledTaskFireCommitCrash(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"scheduled_task_before_commit", "scheduled_task_after_commit"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			boundary := corefixture.NewRouteBoundary(t)
			f, operatorFile := corefixture.EventFixture(t, boundary.URL)
			clock, advanceClock := processClock(t, f, "SUPERAGENT_TEST_SCHEDULED_TASK_CLOCK")
			gate := t.TempDir()
			p := f.Start(clock, "SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "release") })
			binding, token := workBoundaryIssue(t, f, p)
			r := corefixture.ScheduledTaskInput("crash-due", advanceClock(0).Add(time.Minute).Format(time.RFC3339Nano))
			task := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", r)
			advanceClock(time.Minute)
			waitWorkGate(t, gate, stage)
			p.Stop(t, true)
			// Restart at the exact scheduled instant. An uncommitted trigger is
			// still due while an accepted trigger retains its Message and Event.
			resume := t.TempDir()
			p = f.Start(clock, "SUPERAGENT_TEST_GATE_STAGE=scheduled_task_before_fire", "SUPERAGENT_TEST_GATE_DIR="+resume)
			t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(resume, "release"), "release") })
			corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "ready")
			var accepted []model.Message
			if stage == "scheduled_task_before_commit" {
				waitWorkGate(t, resume, "scheduled_task_before_fire")
				require.Equal(t, "active", corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "get_scheduled_task", corefixture.ScheduledTaskGetArgs(task.ID)).Status)
				require.Empty(t, scheduledTaskHistory(t, p, operatorFile, task.ID))
			} else {
				require.Equal(t, "completed", corefixture.WaitScheduledTask(t, p, token, task.ID, "completed").Status)
				accepted = scheduledTaskHistory(t, p, operatorFile, task.ID)
				require.Len(t, accepted, 1)
			}
			require.Equal(t, task.ID, corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", r).ID)
			corefixture.WriteFile(t, filepath.Join(resume, "release"), "release")
			history := waitScheduledTaskHistory(t, p, operatorFile, task.ID, 1)
			if accepted != nil {
				require.Equal(t, accepted, history)
			}
			corefixture.WaitWorkEvent(t, p, history[0].EventID, "sent")
			require.Len(t, corefixture.Page(t, p, "internal-events?messageId="+history[0].ID).Items, 1)
		})
	}
}

func TestScheduledTaskSkipsRestartAndPauseWindows(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	f, operatorFile := corefixture.EventFixture(t, boundary.URL)
	clock, advanceClock := processClock(t, f, "SUPERAGENT_TEST_SCHEDULED_TASK_CLOCK")
	p := f.Start(clock)
	binding, token := workBoundaryIssue(t, f, p)
	start := advanceClock(0)
	first := start.Add(time.Minute).Format(time.RFC3339Nano)
	once := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("missed-once", first))
	recurringInput := corefixture.ScheduledTaskInput("recurring", first)
	recurringInput.Schedule = scheduledtask.ScheduledTaskSchedule{Type: "interval", Every: json.RawMessage(`"1m"`)}
	recurring := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", recurringInput)
	p.Stop(t, false)
	advanceClock(3*time.Minute + time.Second)
	p = f.Start(clock)
	corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "ready")
	corefixture.WaitScheduledTask(t, p, token, once.ID, "completed")
	require.Empty(t, scheduledTaskHistory(t, p, operatorFile, once.ID))
	require.Empty(t, scheduledTaskHistory(t, p, operatorFile, recurring.ID))
	resumed := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "get_scheduled_task", corefixture.ScheduledTaskGetArgs(recurring.ID))
	require.Equal(t, start.Add(4*time.Minute).Format("2006-01-02T15:04:05.000000000Z"), resumed.NextRunAt)
	advanceClock(4 * time.Minute)
	firstMessage := waitScheduledTaskHistory(t, p, operatorFile, recurring.ID, 1)[0]
	corefixture.WaitWorkEvent(t, p, firstMessage.EventID, "sent")
	paused := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "update_scheduled_task", map[string]any{
		"operationId": "pause", "scheduledTaskId": recurring.ID, "expectedRevision": resumed.Revision, "status": "paused",
	})
	require.Empty(t, paused.NextRunAt)
	advanceClock(7*time.Minute + time.Second)
	resumed = corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "update_scheduled_task", map[string]any{
		"operationId": "resume", "scheduledTaskId": recurring.ID, "expectedRevision": paused.Revision, "status": "active",
	})
	require.Equal(t, start.Add(8*time.Minute).Format("2006-01-02T15:04:05.000000000Z"), resumed.NextRunAt)
	require.Len(t, scheduledTaskHistory(t, p, operatorFile, recurring.ID), 1)
	advanceClock(8 * time.Minute)
	history := waitScheduledTaskHistory(t, p, operatorFile, recurring.ID, 2)
	require.Equal(t, history[0].ThreadID, history[1].ThreadID)
	require.NotEqual(t, history[0].ID, history[1].ID)
	require.NotEqual(t, history[0].EventID, history[1].EventID)
}

func TestScheduledTaskDeliveryAcrossIssueBlock(t *testing.T) {
	t.Parallel()
	for _, transition := range []string{"block", "unblock"} {
		t.Run(transition, func(t *testing.T) {
			t.Parallel()
			f, operatorFile := corefixture.EventFixture(t, corefixture.NewRouteBoundary(t).URL)
			p := f.Start()
			binding, token := workBoundaryIssue(t, f, p)
			current := corefixture.RoleWork[issuepkg.Issue](t, p, token, "get_issue", struct{}{})
			reason := corefixture.MarkdownReply("Await confirmation")
			if transition == "unblock" {
				current = corefixture.RoleWork[issuepkg.Issue](t, p, token, "update_issue_block", issueBlockArgs("wait", current.Revision, reason))
			}
			p.Stop(t, false)
			gate := t.TempDir()
			p = f.Start("SUPERAGENT_TEST_GATE_STAGE=issue_before_rpc", "SUPERAGENT_TEST_GATE_DIR="+gate)
			t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "release") })
			corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "ready")
			task := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("wake", corefixture.ScheduledTaskPast))
			message := waitScheduledTaskHistory(t, p, operatorFile, task.ID, 1)[0]
			waitWorkGate(t, gate, "issue_before_rpc")
			change := issueBlockArgs("transition", current.Revision, reason)
			if transition == "unblock" {
				change["reason"] = nil
			}
			changed := corefixture.RoleWork[issuepkg.Issue](t, p, token, "update_issue_block", change)
			require.Equal(t, current.Revision+1, changed.Revision)
			corefixture.WriteFile(t, filepath.Join(gate, "release"), "release")
			require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, message.EventID, "sent").SentAt)
			require.Equal(t, changed, corefixture.RoleWork[issuepkg.Issue](t, p, token, "get_issue", struct{}{}))
		})
	}
}

func triggerOwnedTask(t *testing.T, p *corefixture.Process, operatorFile, id string) model.Receipt {
	t.Helper()
	operator, err := coreserver.ReadOperatorToken(operatorFile)
	require.NoError(t, err)
	status, body := corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/scheduled-tasks/"+id+"/trigger", operator, map[string]string{"operationId": "manual"})
	require.Equal(t, http.StatusOK, status, string(body))
	var receipt model.Receipt
	require.NoError(t, json.Unmarshal(body, &receipt))
	return receipt
}

func TestScheduledTaskIssueLifecycle(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"complete", "cancel"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			boundary := corefixture.NewRouteBoundaryWithRuntime(t, "claude")
			boundary.Driver.AllowResume = true
			f, operatorFile := corefixture.EventFixture(t, boundary.URL)
			clock, advanceClock := processClock(t, f, "SUPERAGENT_TEST_SCHEDULED_TASK_CLOCK")
			p := f.Start(clock)
			binding, token := workBoundaryIssue(t, f, p)
			due := advanceClock(0).Add(time.Minute).Format(time.RFC3339Nano)
			future := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("long-lead", due))
			interval := corefixture.ScheduledTaskInput("interval", due)
			interval.Schedule = scheduledtask.ScheduledTaskSchedule{Type: "interval", Every: json.RawMessage(`"1m"`)}
			recurring := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", interval)
			require.Equal(t, "active", recurring.Status)
			require.Equal(t, 1, recurring.Revision)
			changeStatus := func(task scheduledtask.ScheduledTask, status string) scheduledtask.ScheduledTask {
				t.Helper()
				return corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "update_scheduled_task", map[string]any{
					"operationId": task.ID + "-" + status, "scheduledTaskId": task.ID, "expectedRevision": task.Revision, "status": status,
				})
			}
			paused := changeStatus(corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("paused", due)), "paused")
			read := func(task scheduledtask.ScheduledTask) scheduledtask.ScheduledTask {
				t.Helper()
				return corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "get_scheduled_task", corefixture.ScheduledTaskGetArgs(task.ID))
			}
			p.Stop(t, false)
			gate := t.TempDir()
			p = f.Start(clock, "SUPERAGENT_TEST_GATE_STAGE=issue_before_rpc", "SUPERAGENT_TEST_GATE_DIR="+gate)
			t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "release") })
			corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "ready")
			past := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("claimed-before-terminal", corefixture.ScheduledTaskPast))
			message := waitScheduledTaskHistory(t, p, operatorFile, past.ID, 1)[0]
			waitWorkGate(t, gate, "issue_before_rpc")
			var terminal issuepkg.Issue
			if action == "complete" {
				// The route driver accepts inputs but does not report the agent's turn state.
				observeFixtureState(t, boundary, binding, events.Running)
				terminal = corefixture.RoleWork[issuepkg.Issue](t, p, token, "complete_issue", corefixture.CompleteIssue("accept-issue", 1, message.ID))
				require.Equal(t, "completed", terminal.Status)
			} else {
				terminal = corefixture.RoleWork[issuepkg.Issue](t, p, token, "cancel_issue", corefixture.CancelIssue("cancel-issue", 1))
				require.Equal(t, "canceled", terminal.Status)
			}
			corefixture.WriteFile(t, filepath.Join(gate, "release"), "release")
			if action == "cancel" {
				corefixture.WaitObservedStop(t, p, "session-bindings", binding.ID)
				observeFixtureIdle(t, boundary, binding)
				ready := corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "ready")
				require.Equal(t, binding.Namespace+"/"+binding.Name, ready.Namespace+"/"+ready.Name)
				require.False(t, ready.HandoffPending)
			}
			require.Equal(t, message.EventID, corefixture.WaitDelivered(t, p, message.ID, "issue", binding.OwnerID))
			past = read(past)
			require.Equal(t, "completed", past.Status)
			require.Equal(t, terminal, corefixture.RoleWork[issuepkg.Issue](t, p, token, "get_issue", struct{}{}))
			for _, task := range []scheduledtask.ScheduledTask{future, recurring, paused} {
				require.Equal(t, task, read(task))
			}
			status, data := corefixture.RequestMCPTool(t, p.Endpoint, "create_scheduled_task", token, corefixture.ScheduledTaskInput("terminal", corefixture.ScheduledTaskPast))
			errorCode(t, status, data, http.StatusConflict, "failed_precondition")
			tasks := corefixture.RoleWork[struct{ ScheduledTasks []scheduledtask.ScheduledTask }](t, p, token, "get_issue", map[string][]string{"include": {"scheduledTasks"}})
			require.ElementsMatch(t, []scheduledtask.ScheduledTask{future, recurring, paused, past}, tasks.ScheduledTasks)

			if action == "complete" {
				observeFixtureIdle(t, boundary, binding)
				waitIssueArchive(t, boundary, p, binding)
				status, data = corefixture.RequestMCPTool(t, p.Endpoint, "update_scheduled_task", token, map[string]any{
					"operationId": "archived-pause", "scheduledTaskId": recurring.ID, "expectedRevision": recurring.Revision, "status": "paused",
				})
				errorCode(t, status, data, http.StatusConflict, "stale_binding")
			}
			p.Stop(t, false)
			ref := resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name}
			archived, err := boundary.Svc.ArchiveSessionWithForce(t.Context(), ref, false)
			require.NoError(t, err)
			require.True(t, archived.Spec.Archived)

			// Settlement re-arms automatic archive for a completed Issue. Make the
			// resumed turn visible to MASS before Core can settle its first input.
			const stage = "internal_event_before_settlement"
			settlement := t.TempDir()
			release := func() { corefixture.WriteFile(t, filepath.Join(settlement, "release"), "release") }
			if action == "complete" {
				p = f.Start(clock, "SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+settlement)
				t.Cleanup(release)
			} else {
				p = f.Start(clock)
			}
			startTurn := func() {
				t.Helper()
				if action == "complete" {
					waitWorkGate(t, settlement, stage)
					observeFixtureState(t, boundary, binding, events.Running)
					release()
				}
			}
			checkTurn := func() sessionpkg.SessionBinding {
				t.Helper()
				current, err := boundary.Svc.GetSession(ref)
				require.NoError(t, err)
				require.False(t, current.Spec.Archived)
				require.Equal(t, binding.Namespace+"/"+binding.Name, current.Metadata.Namespace+"/"+current.Metadata.Name)
				if action == "complete" {
					require.Equal(t, events.Running, current.Status.State)
				}
				ready := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+binding.ID)
				require.Equal(t, "ready", ready.State)
				require.Equal(t, binding.ID, ready.ID)
				require.Equal(t, binding.Generation, ready.Generation)
				require.Equal(t, binding.SessionID, ready.SessionID)
				require.Equal(t, binding.Namespace+"/"+binding.Name, ready.Namespace+"/"+ready.Name)
				return ready
			}
			manual := triggerOwnedTask(t, p, operatorFile, recurring.ID)
			startTurn()
			require.Equal(t, manual.EventID, corefixture.WaitDelivered(t, p, manual.MessageID, "issue", binding.OwnerID))
			checkTurn()
			require.Equal(t, recurring, read(recurring))

			if action == "complete" {
				observeFixtureIdle(t, boundary, binding)
				waitIssueArchive(t, boundary, p, binding)
				require.NoError(t, os.Remove(filepath.Join(settlement, stage)))
				require.NoError(t, os.Remove(filepath.Join(settlement, "release")))
			} else {
				archived, err = boundary.Svc.ArchiveSessionWithForce(t.Context(), ref, false)
				require.NoError(t, err)
				require.True(t, archived.Spec.Archived)
			}
			advanceClock(time.Minute)
			startTurn()
			once := waitScheduledTaskHistory(t, p, operatorFile, future.ID, 1)[0]
			require.Equal(t, once.EventID, corefixture.WaitDelivered(t, p, once.ID, "issue", binding.OwnerID))
			require.Equal(t, "completed", read(future).Status)
			history := waitScheduledTaskHistory(t, p, operatorFile, recurring.ID, 2)
			dueArchives := []string{once.EventID + ":" + binding.ID}
			for _, m := range history {
				require.Equal(t, "core%3Ascheduled-task:"+recurring.ID, m.ThreadID)
				require.Equal(t, m.EventID, corefixture.WaitDelivered(t, p, m.ID, "issue", binding.OwnerID))
				if m.EventID != manual.EventID {
					dueArchives = append(dueArchives, m.EventID+":"+binding.ID)
				}
			}
			require.Empty(t, scheduledTaskHistory(t, p, operatorFile, paused.ID))
			require.Equal(t, paused, read(paused))
			require.Equal(t, terminal, corefixture.RoleWork[issuepkg.Issue](t, p, token, "get_issue", struct{}{}))
			next := read(recurring)
			require.Equal(t, "active", next.Status)
			require.Equal(t, recurring.Revision, next.Revision)
			require.Greater(t, next.NextRunAt, recurring.NextRunAt)
			turn := checkTurn()
			stopped := changeStatus(next, "paused")
			require.Equal(t, "paused", stopped.Status)
			require.Equal(t, next.Revision+1, stopped.Revision)
			status, data = corefixture.RequestMCPTool(t, p.Endpoint, "delete_scheduled_task", token, corefixture.ScheduledTaskRevision("stale", next))
			errorCode(t, status, data, http.StatusConflict, "conflict")
			require.Equal(t, stopped, read(recurring))
			if action == "complete" {
				// Either due delivery can settle last. Only its archive belongs to this turn.
				require.NotNil(t, turn.Archive)
				require.Contains(t, dueArchives, turn.Archive.OperationID)
				require.Equal(t, terminal.Revision, turn.Archive.ExpectedRevision)
				require.Eventually(t, func() bool {
					archive := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+binding.ID).Archive
					return archive != nil && archive.OperationID == turn.Archive.OperationID && archive.LastError == "conflict"
				}, 5*time.Second, 30*time.Millisecond, "busy archive %s", turn.Archive.OperationID)
				checkTurn()
				t.Logf("busy archive %s deferred for running Session %s", turn.Archive.OperationID, binding.SessionUID)
			}
			resumed := changeStatus(stopped, "active")
			require.Equal(t, "active", resumed.Status)
			require.Equal(t, stopped.Revision+1, resumed.Revision)
			require.Equal(t, resumed, read(recurring))
			corefixture.RoleWork[map[string]string](t, p, token, "delete_scheduled_task", corefixture.ScheduledTaskRevision("delete", future))
			status, data = corefixture.RequestMCPTool(t, p.Endpoint, "get_scheduled_task", token, corefixture.ScheduledTaskGetArgs(future.ID))
			errorCode(t, status, data, http.StatusNotFound, "not_found")
			reopened := corefixture.RoleWork[issuepkg.Issue](t, p, token, "reopen_issue", corefixture.ReopenIssue("reopen-issue", terminal.Revision))
			require.Equal(t, "active", reopened.Status)
			require.Nil(t, corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+binding.ID).Archive)
			if action == "complete" {
				observeFixtureIdle(t, boundary, binding)
			}
			require.Equal(t, resumed, read(resumed))
			require.Equal(t, paused, read(paused))
			require.Equal(t, []model.Message{message}, scheduledTaskHistory(t, p, operatorFile, past.ID))
			require.Equal(t, history, scheduledTaskHistory(t, p, operatorFile, recurring.ID))
		})
	}
}

func TestInternalEventScheduledTaskLateReceiptAfterIssueCompletion(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	f, operatorFile := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	binding, token := workBoundaryIssue(t, f, p)
	p.Stop(t, false)

	stage := "internal_event_before_settlement"
	gate := t.TempDir()
	p = f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "release") })
	corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "ready")
	task := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("accepted-before-completion", corefixture.ScheduledTaskPast))
	message := waitScheduledTaskHistory(t, p, operatorFile, task.ID, 1)[0]
	waitWorkGate(t, gate, stage)
	require.Equal(t, "dispatching", corefixture.ReadRecord[corefixture.WorkEventRecord](t, p, "internal-events/"+message.EventID).Status)

	done := corefixture.RoleWork[issuepkg.Issue](t, p, token, "complete_issue", corefixture.CompleteIssue("complete-issue", 1, message.ID))
	require.Equal(t, "dispatching", corefixture.ReadRecord[corefixture.WorkEventRecord](t, p, "internal-events/"+message.EventID).Status)
	corefixture.RoleWork[issuepkg.Issue](t, p, token, "reopen_issue", corefixture.ReopenIssue("reopen", done.Revision))
	require.Equal(t, "dispatching", corefixture.ReadRecord[corefixture.WorkEventRecord](t, p, "internal-events/"+message.EventID).Status)
	corefixture.WriteFile(t, filepath.Join(gate, "release"), "release")
	db := issueRecoveryDB(t, f)
	require.Eventually(t, func() bool {
		var accepted bool
		err := db.QueryRowContext(t.Context(), `SELECT attempts->>'$[#-1].outcome'='delivered'
 AND attempts->>'$[#-1].acceptance.sent'=1 FROM internal_events WHERE event_id=?`, message.EventID).Scan(&accepted)
		return err == nil && accepted
	}, 5*time.Second, 25*time.Millisecond)
	require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, message.EventID, "sent").SentAt)
}

func TestCanceledIssueResumesForNewScheduledInput(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundaryWithRuntime(t, "claude")
	boundary.Driver.AllowResume = true
	f, operator := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	b, token := workBoundaryIssue(t, f, p)
	task := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("later", corefixture.ScheduledTaskLater))
	canceled := corefixture.RoleWork[issuepkg.Issue](t, p, token, "cancel_issue", corefixture.CancelIssue("cancel", 1))
	corefixture.WaitObservedStop(t, p, "session-bindings", b.ID)
	observeFixtureIdle(t, boundary, b)
	corefixture.WaitBinding(t, p, "issue", b.OwnerID, "dormant")
	message := triggerOwnedTask(t, p, operator, task.ID)
	require.Equal(t, message.EventID, corefixture.WaitDelivered(t, p, message.MessageID, "issue", b.OwnerID))
	ready := corefixture.WaitBinding(t, p, "issue", b.OwnerID, "ready")
	require.Equal(t, b.ID, ready.ID)
	require.Equal(t, b.Namespace+"/"+b.Name, ready.Namespace+"/"+ready.Name)
	require.Equal(t, canceled, corefixture.RoleWork[issuepkg.Issue](t, p, token, "get_issue", struct{}{}))
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	require.Len(t, boundary.Driver.Inputs[boundary.NativeID(t, b.SessionID)], 2)
	require.Contains(t, boundary.Driver.Inputs[boundary.NativeID(t, b.SessionID)][1].Content[0].Text.Text, message.EventID)
}
