package browserfixture

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	metricexport "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	traceexport "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

type observerBrowserAudit struct {
	mu          sync.Mutex
	methods     map[string]int
	closeLatest func()
	polls       atomic.Int64
	offers      atomic.Int64
	pending     atomic.Int64
	sends       atomic.Int64
	webTraces   atomic.Int64
	webMetrics  atomic.Int64
}

func (a *observerBrowserAudit) startWebOTLPReceiver(t *testing.T) string {
	t.Helper()
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "cannot read OTLP payload", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/v1/traces":
			var traces traceexport.ExportTraceServiceRequest
			if err := proto.Unmarshal(data, &traces); err != nil || len(traces.GetResourceSpans()) == 0 {
				http.Error(w, "expected OTLP traces", http.StatusBadRequest)
				return
			}
			a.webTraces.Add(1)
		case "/v1/metrics":
			var metrics metricexport.ExportMetricsServiceRequest
			if err := proto.Unmarshal(data, &metrics); err != nil || len(metrics.GetResourceMetrics()) == 0 {
				http.Error(w, "expected OTLP metrics", http.StatusBadRequest)
				return
			}
			a.webMetrics.Add(1)
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(receiver.Close)
	return receiver.URL
}

func (a *observerBrowserAudit) recordRPC(method string, closeConnection func()) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.methods[method]++
	if method == "session.subscribe" {
		a.closeLatest = closeConnection
	}
	return false
}

func (a *observerBrowserAudit) cutObservation() bool {
	a.mu.Lock()
	closeConnection := a.closeLatest
	a.closeLatest = nil
	a.mu.Unlock()
	if closeConnection == nil {
		return false
	}
	closeConnection()
	return true
}

func (a *observerBrowserAudit) pollOutbox(ctx context.Context, endpoint, token, sentID string) {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+corefixture.ChannelOutboxPath+"?view=delivery&limit=200", http.NoBody)
			if err != nil {
				return
			}
			req.Header.Set("Authorization", "Bearer "+token)
			corefixture.SetTriggerHeaders(req, corefixture.TriggerSource)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				continue
			}
			var page struct {
				Items []core.OutboxItem
			}
			err = json.NewDecoder(resp.Body).Decode(&page)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK {
				continue
			}
			a.polls.Add(1)
			for _, item := range page.Items {
				if item.ID == sentID {
					a.offers.Add(1)
				}
				if item.Content.Type == "markdown" && string(item.Content.Data) == string(corefixture.MarkdownReply("Observer reply pending").Data) {
					a.pending.Add(1)
				}
			}
		}
	}
}

// These controls live on a separate loopback listener in the Go fixture.
// Browser traffic is observed through the production Core listener.
func serveObserverBrowserAudit(t *testing.T, audit *observerBrowserAudit, boundary *corefixture.RouteBoundary, f *corefixture.Fixture, p *corefixture.Process, binding core.SessionBinding, roleToken string) string {
	t.Helper()
	var sentID string
	for _, row := range corefixture.Page(t, p, "outbox-messages?preview=true").Items {
		var item struct {
			ID      string `json:"id"`
			Preview string `json:"preview"`
		}
		require.NoError(t, json.Unmarshal(row, &item))
		if item.Preview == "Observer reply sent" {
			sentID = item.ID
		}
	}
	require.NotEmpty(t, sentID)
	emit := func(ctx context.Context, text string, stored bool) error {
		return emitObserverMessage(ctx, boundary.Driver, binding, text, stored)
	}
	require.NoError(t, emit(t.Context(), "Stored before browsing <b>plain text</b> "+f.Token+" "+roleToken, true))

	pathCore := seedMessagePathObserver(t)
	conversation := corefixture.SeedTopicConversation(t, 22)
	rebound := seedObserverSessionReuse(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /message-path-fixture", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"endpoint": pathCore})
	})
	mux.HandleFunc("GET /topic-conversation-fixture", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"endpoint": conversation.Process.Endpoint})
	})
	mux.HandleFunc("POST /topic-conversation-fixture/report", func(w http.ResponseWriter, r *http.Request) {
		if err := corefixture.PostReport(r.Context(), conversation.Process, conversation.IssueToken, conversation.Report); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /session-reuse-fixture", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rebound)
	})
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, _ *http.Request) {
		audit.mu.Lock()
		methods := maps.Clone(audit.methods)
		audit.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rpc": methods, "polls": audit.polls.Load(), "sentOffers": audit.offers.Load(), "pendingOffers": audit.pending.Load(),
			"channelSends": audit.sends.Load(), "sentId": sentID, "sessionBindingId": binding.ID,
		})
	})
	mux.HandleFunc("GET /web-telemetry", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]int64{"traces": audit.webTraces.Load(), "metrics": audit.webMetrics.Load()})
	})
	mux.HandleFunc("POST /emit-live", func(w http.ResponseWriter, r *http.Request) {
		if err := emit(r.Context(), "Live before disconnect "+f.Token+" "+roleToken, false); err != nil {
			http.Error(w, "could not publish test event", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /emit-stored", func(w http.ResponseWriter, r *http.Request) {
		if err := emit(r.Context(), "Stored while live", true); err != nil {
			http.Error(w, "could not publish test event", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /disconnect", func(w http.ResponseWriter, r *http.Request) {
		if !audit.cutObservation() {
			http.Error(w, "no subscription to disconnect", http.StatusConflict)
			return
		}
		for index, text := range []string{"Transient during disconnect", "Stored during disconnect"} {
			if err := emit(r.Context(), text, index == 1); err != nil {
				http.Error(w, "could not publish test event", http.StatusInternalServerError)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	port := os.Getenv("SUPERAGENT_OBSERVER_AUDIT_PORT")
	if port == "" {
		port = "18795"
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:"+port)
	require.NoError(t, err)
	control := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	done := make(chan error, 1)
	go func() { done <- control.Serve(listener) }()
	ctx, cancel := context.WithCancel(t.Context())
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		audit.pollOutbox(ctx, p.Endpoint, f.Token, sentID)
	}()
	t.Cleanup(func() {
		cancel()
		<-pollDone
		require.NoError(t, control.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
		t.Logf("Observer audit released; Outbox polls=%d sent offers=%d controlled sends=%d", audit.polls.Load(), audit.offers.Load(), audit.sends.Load())
	})
	return "http://" + listener.Addr().String()
}

func emitObserverMessage(ctx context.Context, driver *corefixture.RouteDriver, binding core.SessionBinding, text string, stored bool) error {
	message := events.MessagePayload{MessageID: uuid.NewString(), Content: []events.ContentBlock{events.Text(text)}}
	var payload events.Payload = events.MessageChunk(message)
	if stored {
		payload = events.AgentMessage(message)
	}
	return emitObserverEvent(ctx, driver, binding, message.MessageID, payload)
}

func emitObserverEvent(ctx context.Context, driver *corefixture.RouteDriver, binding core.SessionBinding, itemID string, payload events.Payload) error {
	driverID := binding.Namespace + "/" + binding.Name
	driver.Mu.Lock()
	source := driver.Sources[driverID]
	driver.Mu.Unlock()
	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), ItemID: itemID, Time: time.Now().UTC(),
		Namespace: binding.Namespace, SessionName: binding.Name, SessionID: driverID,
	}, payload, source)
	if err != nil {
		return err
	}
	return driver.Pipe.Send(ctx, event)
}

func seedObserverSessionReuse(t *testing.T) map[string]string {
	t.Helper()
	// Exercise the verified Claude release path against MASS with a controlled native driver.
	boundary := corefixture.NewRouteBoundaryWithRuntime(t, "claude")
	boundary.Driver.Mu.Lock()
	boundary.Driver.AllowResume = true
	boundary.Driver.InjectReceipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}
	boundary.Driver.Mu.Unlock()
	f, operatorFile := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	message := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput("reuse-issue-session", "reuse-issue-session"))
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("reuse-issue-session", []string{message.MessageID}, f.Dir))
	topic := corefixture.WaitBinding(t, p, "topic", route.Targets[0].TopicID, "ready")
	topicToken := corefixture.RoleToken(t, f, topic)
	create := corefixture.IssueInput(f.Dir, "reuse-issue-session")
	create.Title, create.Start = "Resume the sample Issue Session", true
	work := corefixture.RoleWork[core.WorkReceipt](t, p, topicToken, "create_issue", create)
	original := corefixture.WaitBinding(t, p, "issue", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, original.StartEventID, "sent")
	state := events.Idle
	require.NoError(t, emitObserverEvent(t.Context(), boundary.Driver, original, "", events.StateUpdate{State: &state}))
	require.Eventually(t, func() bool {
		session, err := boundary.Svc.GetSession(resource.SessionRef{SessionID: original.SessionID})
		return err == nil && session.Status.State == events.Idle
	}, 5*time.Second, 25*time.Millisecond)
	const stored = "Session history recorded before the binding changed"
	require.NoError(t, emitObserverMessage(t.Context(), boundary.Driver, original, stored, true))
	require.Eventually(t, func() bool {
		status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/session-bindings/"+original.ID+"/history", "", nil)
		return status == http.StatusOK && strings.Contains(string(data), stored)
	}, 5*time.Second, 25*time.Millisecond)
	oldReport := corefixture.RoleWork[core.Report](t, p, corefixture.RoleToken(t, f, original), "submit_report", core.ReportRequest{
		OperationID: "before-reuse", Kind: "progress", Summary: "Report before Session reuse", GoalRevision: original.StartGoalRevision,
	})
	canceled := corefixture.RoleWork[core.WorkReceipt](t, p, topicToken, "issue_cancel", corefixture.IssueLifecycle("cancel-reuse", work.Issue))
	corefixture.WaitObservedStop(t, p, "session-bindings", original.ID)
	settled := corefixture.RecoverRoleBinding(t, p, operatorFile, corefixture.RecoveryFor("settle-reuse", "settle", original.ID))
	require.True(t, settled.Close.Reusable)
	reopened := corefixture.RoleWork[core.WorkReceipt](t, p, topicToken, "issue_reopen", corefixture.IssueLifecycle("reopen-reuse", canceled.Issue))
	started := corefixture.RoleWork[core.WorkReceipt](t, p, topicToken, "start_issue", corefixture.StartRequest("start-reuse", reopened.Issue))
	current := corefixture.WaitBinding(t, p, "issue", started.SessionBinding.ID, "ready")
	require.NotEqual(t, original.ID, current.ID)
	require.Equal(t, original.SessionID, current.SessionID)
	require.Equal(t, original.SessionUID, current.SessionUID)
	corefixture.WaitWorkEvent(t, p, current.StartEventID, "sent")
	newReport := corefixture.RoleWork[core.Report](t, p, corefixture.RoleToken(t, f, current), "submit_report", core.ReportRequest{
		OperationID: "after-reuse", Kind: "progress", Summary: "Report after Session reuse", GoalRevision: current.StartGoalRevision,
	})
	return map[string]string{
		"endpoint": p.Endpoint, "issueId": work.Issue.ID, "originalSessionBindingId": original.ID, "currentSessionBindingId": current.ID,
		"originalReportId": oldReport.ID, "currentReportId": newReport.ID, "retainedHistory": stored,
	}
}
