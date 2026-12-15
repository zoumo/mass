package browserfixture

import (
	"encoding/json"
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
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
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
	p := f.Start("SUPERAGENT_TEST_EVENTS=" + corefixture.TestProducerToken)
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
	returned := corefixture.RoleWork[core.Relation](t, p, corefixture.RoleToken(t, f, issue), "decline_trigger_message", core.DeclineMessageRequest{EventID: decision.Targets[0].EventIDs[m.MessageID], Reason: "Observer return reason"})
	corefixture.WaitDelivered(t, p, m.MessageID, "router", "")
	corefixture.Decide(t, p, token, core.RouteRequest{
		OperationID: "observer-ignore", MessageIDs: []string{m.MessageID}, RequestEventIDs: map[string]string{m.MessageID: returned.ID},
		Reason: "Observer ignore reason",
	})
	finishedInput := corefixture.TriggerInput("observer-finished")
	corefixture.SetTriggerConversation(&finishedInput, "observer-finished")
	finished := corefixture.SubmitTriggerInput(t, p, f, finishedInput)
	finishedRoute := corefixture.NewRoute("observer-finished", f.Dir, finished)
	finishedRoute.Targets[0].Create.Title = "Archived sample Issue"
	finishedDecision := corefixture.Decide(t, p, token, finishedRoute)
	finishedBinding := corefixture.WaitBinding(t, p, "issue", finishedDecision.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, finished.MessageID, "issue", finishedBinding.OwnerID)
	corefixture.RoleWork[core.Issue](t, p, corefixture.RoleToken(t, f, finishedBinding), "issue_complete", core.CompleteRequest{
		OperationID: "observer-finished-accept", ExpectedRevision: 1, Reason: "Reviewed the archived result", Evidence: []string{"artifacts/archive.log"},
	})
	boundary.Driver.Mu.Lock()
	boundary.Driver.InjectReceipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}
	boundary.Driver.Mu.Unlock()
	corefixture.QueueInternal(t, p, corefixture.NewInternalEvent("browser-accepted", "context_supplement", corefixture.EventParty{Kind: "router"}))
	corefixture.WaitWorkEvent(t, p, "browser-accepted", "sent")
	issueToken := corefixture.RoleToken(t, f, issue)
	taskRequest := corefixture.ScheduledTaskInput("observer-scheduled-task", corefixture.ScheduledTaskLater)
	task := corefixture.RoleWork[core.ScheduledTask](t, p, issueToken, "create_scheduled_task", taskRequest)
	content := []events.ContentBlock{events.Text("Review the archived build.")}
	corefixture.RoleWork[core.ScheduledTask](t, p, issueToken, "update_scheduled_task", core.UpdateScheduledTaskRequest{
		ScheduledTaskRevision: corefixture.ScheduledTaskRevision("observer-scheduled-task-update", task),
		Schedule:              &core.ScheduledTaskSchedule{Type: "once", RunAt: corefixture.ScheduledTaskPast}, Content: &content,
	})
	corefixture.WaitScheduledTask(t, p, issueToken, task.ID, "completed")
	scheduledMessage := corefixture.ReadRecord[struct{ Items []core.Message }](t, p, "trigger-messages?order=newest&limit=1").Items[0]
	require.Equal(t, "core:scheduled-task", scheduledMessage.Source)
	require.Equal(t, content, scheduledMessage.Content)
	corefixture.WaitWorkEvent(t, p, scheduledMessage.EventID, "sent")
	create := corefixture.TicketInput(f.Dir, "observer-ticket")
	create.Title = "Verify sample build"
	create.Goal = "Run the sample build and inspect its exit code."
	create.Materials = []core.Material{{Label: "Build notes", URI: "artifacts/build-notes.md"}}
	create.Start = true
	work := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "create_ticket", create)
	ticket := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	corefixture.RoleWork[core.Issue](t, p, issueToken, "update_issue", corefixture.PRUpdate("observer-pr-without-input", 1, corefixture.InternalPR))
	work.Ticket = corefixture.RoleWork[core.WorkReceipt](t, p, corefixture.RoleToken(t, f, ticket), "update_ticket",
		corefixture.PRUpdate("observer-pr-with-input", work.Ticket.Revision, corefixture.FirstPR)).Ticket
	corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("observer-pr", corefixture.FirstPR, "Synthetic PR review arrived."))
	report := corefixture.RoleWork[core.Report](t, p, corefixture.RoleToken(t, f, ticket), "submit_report",
		core.ReportRequest{
			OperationID: "observer-report", Kind: "ready", Summary: "Sample build verified",
			Details: "Build exited with code 0.", Evidence: []string{"artifacts/build.log"}, GoalRevision: work.SessionBinding.StartGoalRevision,
		})
	corefixture.WaitWorkEvent(t, p, report.EventID, "sent")
	corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_complete", core.CompleteTicketRequest{
		TicketID:    work.Ticket.ID,
		OperationID: "observer-complete", ExpectedRevision: work.Ticket.Revision,
		Reason: "Reviewed the sample build log", Evidence: []string{"artifacts/build.log"},
	})
	create.OperationID = "observer-blocked"
	create.Title = "Review blocked build"
	blocked := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "create_ticket", create)
	corefixture.WaitWorkEvent(t, p, blocked.SessionBinding.StartEventID, "sent")
	blockedTicket := corefixture.WaitBinding(t, p, "ticket", blocked.SessionBinding.ID, "ready")
	corefixture.RoleWork[core.Report](t, p, corefixture.RoleToken(t, f, blockedTicket), "submit_report", core.ReportRequest{
		OperationID: "observer-blocked-report", Kind: "progress", Summary: "Archive review in progress",
		GoalRevision: blocked.SessionBinding.StartGoalRevision,
	})
	updated := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_update_requirements", core.UpdateRequirementsRequest{
		OperationID: "observer-update-requirements", TicketID: blocked.Ticket.ID, ExpectedRevision: blocked.Ticket.Revision,
		Goal: "Inspect the archived build output.", NotifyTicketSession: true,
	})
	corefixture.WaitWorkEvent(t, p, updated.NotificationEventID, "sent")
	markdown := core.StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":"### Archive review checklist\n\nThe **current build** is ready for review.\n\n- Check the build log\n- Compare the manifest with the previous build\n\nRun ` + "`" + `make verify` + "`" + ` before approving."}`)}
	checklist := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_session_input", core.TicketSessionInputRequest{
		OperationID: "observer-archive-checklist", TicketID: blocked.Ticket.ID, ExpectedRevision: updated.Ticket.Revision,
		Mode: "context_supplement", Content: &markdown,
	})
	corefixture.WaitWorkEvent(t, p, checklist.NotificationEventID, "sent")
	card := core.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"**Which archive should we review?**","options":[{"id":"current","label":"Current build"},{"id":"previous","label":"Previous build"}]}`)}
	supplement := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_session_input", core.TicketSessionInputRequest{
		OperationID: "observer-supplement", TicketID: blocked.Ticket.ID, ExpectedRevision: checklist.Ticket.Revision,
		Mode: "context_supplement", Content: &card,
	})
	corefixture.WaitWorkEvent(t, p, supplement.NotificationEventID, "sent")
	_ = corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_update_blockers", core.UpdateBlockersRequest{
		OperationID: "observer-add-blockers", TicketID: blocked.Ticket.ID, ExpectedRevision: supplement.Ticket.Revision,
		Add: []core.BlockerInput{corefixture.Human("Confirm the archive with the reviewer"), corefixture.Dependency(work.Ticket)},
	})

	create.OperationID, create.Title = "observer-canceled", "Canceled sample validation"
	canceled := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "create_ticket", create)
	corefixture.WaitWorkEvent(t, p, canceled.SessionBinding.StartEventID, "sent")
	archived := corefixture.WaitBinding(t, p, "ticket", canceled.SessionBinding.ID, "ready")
	storeObserverMessage(t, p, boundary.Driver, archived, "Stored before the Ticket was archived")
	cancel := corefixture.TicketLifecycle("observer-cancel", canceled.Ticket)
	cancel.Reason = "The sample build was withdrawn"
	stopped := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "ticket_cancel", cancel)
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
