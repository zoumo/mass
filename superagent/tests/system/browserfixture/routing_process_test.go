package browserfixture

import (
	"encoding/json"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestRoutingObserverBrowserFixture(t *testing.T) {
	if os.Getenv("SUPERAGENT_ROUTING_BROWSER_TEST") != "1" {
		t.Skip("explicit routing browser fixture only")
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(signals)
	started := time.Now()
	boundary := corefixture.NewRouteBoundary(t)
	audit := &observerBrowserAudit{methods: make(map[string]int)}
	boundary.URL = corefixture.ProxyRPC(t, boundary.URL, audit.recordRPC, func() {})
	f := corefixture.New(t)

	f.ConfigureExecution(boundary.URL)
	data, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	port := os.Getenv("SUPERAGENT_ROUTING_BROWSER_PORT")
	if port == "" {
		port = "18794"
	}
	oldListen, _, _ := strings.Cut(strings.SplitN(string(data), "listen: ", 2)[1], "\n")
	corefixture.WriteFile(t, f.Config, strings.Replace(string(data), "listen: "+oldListen, "listen: 127.0.0.1:"+port, 1))
	otlp := audit.startWebOTLPReceivers(t)
	p := f.Start()
	traces := corefixture.New(t).Start(otlp.env(true, false)...)
	metricsFixture := corefixture.New(t)
	metricsFixture.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	metrics := metricsFixture.Start(otlp.env(false, true)...)
	corefixture.WaitBinding(t, metrics, "router", "", "ready")
	disabled := corefixture.New(t).Start(otlp.env(false, false)...)
	both := corefixture.New(t).Start(otlp.env(true, true)...)
	telemetryEndpoints := map[string]string{
		"traces": traces.Endpoint, "metrics": metrics.Endpoint, "disabled": disabled.Endpoint, "both": both.Endpoint,
	}
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	token := corefixture.RoleToken(t, f, router)
	m := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("observer-routing"))
	r := corefixture.NewRoute("observer-routing", f.Dir, m)
	r.Targets[0].Create.Title = "Observer routing Issue"
	decision := corefixture.Decide(t, p, token, r)
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, m.MessageID, "issue", issue.OwnerID)
	returned := corefixture.RoleWork[routing.Relation](t, p, corefixture.RoleToken(t, f, issue), "decline_trigger_message", routing.DeclineMessageRequest{EventID: decision.Targets[0].EventIDs[m.MessageID], Reason: "Observer return reason"})
	corefixture.WaitDelivered(t, p, m.MessageID, "router", "")
	otherInput := corefixture.TriggerInput("batch-ignore")
	corefixture.SetTriggerConversation(&otherInput, "batch-ignore")
	other := corefixture.SubmitTriggerInput(t, p, f, otherInput)
	corefixture.WaitDelivered(t, p, other.MessageID, "router", "")
	corefixture.Decide(t, p, token, routing.RouteRequest{
		OperationID: "observer-ignore", MessageIDs: []string{other.MessageID, m.MessageID},
		RequestEventIDs: map[string]string{other.MessageID: other.EventID, m.MessageID: returned.ID},
		Reason:          "Observer ignore reason",
	})
	finishedInput := corefixture.TriggerInput("observer-finished")
	corefixture.SetTriggerConversation(&finishedInput, "observer-finished")
	finished := corefixture.SubmitTriggerInput(t, p, f, finishedInput)
	finishedRoute := corefixture.NewRoute("observer-finished", f.Dir, finished)
	finishedRoute.Targets[0].Create.Title = "Archived sample Issue"
	finishedDecision := corefixture.Decide(t, p, token, finishedRoute)
	finishedBinding := corefixture.WaitBinding(t, p, "issue", finishedDecision.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, finished.MessageID, "issue", finishedBinding.OwnerID)
	corefixture.RoleWork[issuepkg.Issue](t, p, corefixture.RoleToken(t, f, finishedBinding), "complete_issue", corefixture.CompleteIssue("finish", 1, finished.MessageID))
	boundary.Driver.Mu.Lock()
	boundary.Driver.InjectReceipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}
	boundary.Driver.Mu.Unlock()
	issueToken := corefixture.RoleToken(t, f, issue)
	corefixture.RoleWork[issuepkg.Issue](t, p, issueToken, "update_issue_summary", map[string]any{"operationId": "observer-summary", "expectedRevision": 1, "summary": corefixture.MarkdownReply("Review the **sample build** and archive.")})
	taskRequest := corefixture.ScheduledTaskInput("observer-scheduled-task", corefixture.ScheduledTaskLater)
	task := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, issueToken, "create_scheduled_task", taskRequest)
	content := []events.ContentBlock{events.Text("Review the archived build.")}
	corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, issueToken, "update_scheduled_task", scheduledtask.UpdateScheduledTaskRequest{
		ScheduledTaskRevision: corefixture.ScheduledTaskRevision("observer-scheduled-task-update", task),
		Schedule:              &scheduledtask.ScheduledTaskSchedule{Type: "once", RunAt: corefixture.ScheduledTaskPast}, Content: &content,
	})
	corefixture.WaitScheduledTask(t, p, issueToken, task.ID, "completed")
	scheduledMessage := corefixture.ReadRecord[struct{ Items []model.Message }](t, p, "trigger-messages?order=newest&limit=1").Items[0]
	require.Equal(t, "core:scheduled-task", scheduledMessage.Source)
	require.Equal(t, content, scheduledMessage.Content)
	corefixture.WaitWorkEvent(t, p, scheduledMessage.EventID, "sent")
	create := corefixture.TicketInput(f.Dir, "observer-ticket")
	create.Title = "Verify sample build"
	create.Content = corefixture.WorkContent("Run the sample build and inspect its exit code. See artifacts/build-notes.md")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", create)
	ticket := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	corefixture.RoleWork[json.RawMessage](t, p, issueToken, "register_pull_requests", corefixture.PRRegistration("observer-pr-without-input", corefixture.InternalPR))
	corefixture.RoleWork[json.RawMessage](t, p, corefixture.RoleToken(t, f, ticket), "register_pull_requests", corefixture.PRRegistration("observer-pr-with-input", corefixture.FirstPR))
	corefixture.RoleWork[json.RawMessage](t, p, issueToken, "unsubscribe_thread", map[string]string{"operationId": "leave-internal", "threadId": corefixture.InternalPR})
	corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("observer-pr", corefixture.FirstPR, "Synthetic PR review arrived."))
	reply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, ticket), "reply_issue", ticketpkg.ReplyIssueRequest{OperationID: "build", Content: corefixture.MarkdownReply("Sample build verified. Build exited with code 0. See artifacts/build.log")})
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
	corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "complete_ticket", ticketpkg.TicketRequest{
		TicketID:    work.Ticket.ID,
		OperationID: "observer-complete", ExpectedRevision: work.Ticket.Revision,
		Content: corefixture.WorkContent("Reviewed the sample build log"), Refs: []ticketpkg.EventReference{{Kind: "internal_event", ID: reply.EventID}},
	})
	create.OperationID = "observer-blocked"
	create.Title = "Review blocked build"
	blocked := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", create)
	corefixture.WaitWorkEvent(t, p, blocked.SessionBinding.StartEventID, "sent")
	blockedTicket := corefixture.WaitBinding(t, p, "ticket", blocked.SessionBinding.ID, "ready")
	corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, blockedTicket), "reply_issue", ticketpkg.ReplyIssueRequest{OperationID: "archive", Content: corefixture.MarkdownReply("Archive review in progress")})
	updated := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "send_to_ticket", ticketpkg.TicketRequest{OperationID: "inspect", TicketID: blocked.Ticket.ID, ExpectedRevision: blocked.Ticket.Revision, Content: corefixture.WorkContent("Inspect the archived build output.")})
	corefixture.WaitWorkEvent(t, p, updated.NotificationEventID, "sent")
	markdown := model.StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":"### Archive review checklist\n\nThe **current build** is ready for review.\n\n- Check the build log\n- Compare the manifest with the previous build\n\nRun ` + "`" + `make verify` + "`" + ` before approving."}`)}
	checklist := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "supplement_ticket", ticketpkg.TicketRequest{
		OperationID: "observer-archive-checklist", TicketID: blocked.Ticket.ID, ExpectedRevision: updated.Ticket.Revision,
		Content: &markdown,
	})
	corefixture.WaitWorkEvent(t, p, checklist.NotificationEventID, "sent")
	card := model.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"**Which archive should we review?**","options":[{"id":"current","label":"Current build"},{"id":"previous","label":"Previous build"}]}`)}
	supplement := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "supplement_ticket", ticketpkg.TicketRequest{
		OperationID: "observer-supplement", TicketID: blocked.Ticket.ID, ExpectedRevision: checklist.Ticket.Revision,
		Content: &card,
	})
	corefixture.WaitWorkEvent(t, p, supplement.NotificationEventID, "sent")
	_ = corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "block_ticket", ticketpkg.TicketRequest{
		OperationID: "observer-block", TicketID: blocked.Ticket.ID, ExpectedRevision: supplement.Ticket.Revision,
		Content: corefixture.WorkContent("Confirm the archive with the reviewer"),
	})

	create.OperationID, create.Title = "observer-canceled", "Canceled sample validation"
	canceled := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", create)
	corefixture.WaitWorkEvent(t, p, canceled.SessionBinding.StartEventID, "sent")
	archived := corefixture.WaitBinding(t, p, "ticket", canceled.SessionBinding.ID, "ready")
	storeObserverMessage(t, p, boundary.Driver, archived, "Stored before the Ticket was archived")
	cancel := corefixture.TicketLifecycle("observer-cancel", canceled.Ticket)
	cancel.Content = corefixture.WorkContent("The sample build was withdrawn")
	stopped := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "cancel_ticket", cancel)
	_ = corefixture.WaitObservedStop(t, p, "session-bindings", stopped.SessionBinding.ID)
	channel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/send" {
			http.NotFound(w, r)
			return
		}
		audit.sends.Add(1)
		_, _ = io.WriteString(w, "observer-actual-message")
	}))
	t.Cleanup(channel.Close)
	seedObserverOutbox(t, p, f, token, channel.URL)
	auditEndpoint := serveObserverBrowserAudit(t, audit, boundary, f, p, issue, router, issueToken, telemetryEndpoints)
	t.Logf("routing browser fixture ready endpoint=%s audit=%s issue=%s pid=%d elapsed=%s",
		p.Endpoint, auditEndpoint, issue.OwnerID, os.Getpid(), time.Since(started))
	<-signals
	p.Stop(t, false)
	for _, credential := range []string{f.Token, token, issueToken} {
		if strings.Contains(p.Stderr.String(), credential) {
			t.Error("Core logs leaked a fixture credential")
		}
	}
	t.Log("Core logs contain no fixture source or role credentials")
}
