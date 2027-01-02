package browserfixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type observerBrowserAudit struct {
	mu          sync.Mutex
	methods     map[string]int
	targets     map[string]map[string]int
	closeLatest func()
	polls       atomic.Int64
	offers      atomic.Int64
	pending     atomic.Int64
	sends       atomic.Int64
	webTraces   atomic.Int64
	webMetrics  atomic.Int64
	liveActive  atomic.Pointer[float64]
	cutWorkRead atomic.Bool
}

func (a *observerBrowserAudit) recordRPC(method string, params json.RawMessage, closeConnection func()) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.methods[method]++
	var request struct {
		SessionRef resource.SessionRef `json:"sessionRef"`
		Metadata   resource.Metadata   `json:"metadata"`
	}
	if json.Unmarshal(params, &request) == nil {
		namespace, name := request.SessionRef.Namespace, request.SessionRef.Name
		if name == "" {
			namespace, name = request.Metadata.Namespace, request.Metadata.Name
		}
		if name != "" {
			key := namespace + "/" + name
			if a.targets[key] == nil {
				a.targets[key] = make(map[string]int)
			}
			a.targets[key][method]++
		}
	}
	if method == "session/subscribe" {
		a.closeLatest = closeConnection
	}
	if method == "session/get" && a.cutWorkRead.Load() {
		closeConnection()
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
				Items []delivery.OutboxItem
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
func serveObserverBrowserAudit(t *testing.T, audit *observerBrowserAudit, boundary *corefixture.RouteBoundary, f *corefixture.Fixture, p *corefixture.Process, binding, router sessionpkg.SessionBinding, roleToken string) string {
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
	storeObserverMessage(t, p, boundary.Driver, router, "Router history stored before browsing")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		audit.mu.Lock()
		methods := maps.Clone(audit.methods)
		if target := r.URL.Query().Get("target"); target != "" {
			methods = maps.Clone(audit.targets[target])
			if methods == nil {
				methods = map[string]int{}
			}
		}
		audit.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rpc": methods, "polls": audit.polls.Load(), "sentOffers": audit.offers.Load(), "pendingOffers": audit.pending.Load(),
			"channelSends": audit.sends.Load(), "sentId": sentID, "sessionBindingId": binding.ID, "issueId": binding.OwnerID,
		})
	})
	mux.HandleFunc("POST /chat-interaction/{kind}", func(w http.ResponseWriter, r *http.Request) {
		kind := events.InteractionKind(r.PathValue("kind"))
		request := events.InteractionRequest{Kind: kind}
		switch kind {
		case events.InteractionPermission:
			request.Title = "Fixture late approval"
			request.Options = []events.PermissionOption{{
				OptionID: "allow", Name: "Approve fixture once", Kind: events.PermissionAllow, Scope: events.PermissionScopeOnce,
			}}
		case events.InteractionForm:
			request.Message = "Fixture live question"
			request.RequestedSchema = map[string]any{"type": "object"}
		default:
			http.Error(w, "unknown test interaction", http.StatusBadRequest)
			return
		}
		session, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})
		if err != nil {
			http.Error(w, "could not resolve the fixture Session", http.StatusInternalServerError)
			return
		}
		boundary.Driver.Mu.Lock()
		source := boundary.Driver.Sources[session.Status.NativeID]
		boundary.Driver.Mu.Unlock()
		event, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), Time: time.Now().UTC(),
			SessionID: session.Status.NativeID, Namespace: binding.Namespace, SessionName: binding.Name,
		}, events.InteractionRequested{Interaction: "fixture-" + events.InteractionRef(kind), Request: request}, source)
		if err == nil {
			err = boundary.Driver.RequestInteraction(r.Context(), event)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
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
	mux.HandleFunc("POST /emit-router-stored", func(w http.ResponseWriter, r *http.Request) {
		if err := emitObserverMessage(r.Context(), boundary.Driver, router, "Router history stored while viewing", true); err != nil {
			http.Error(w, "could not publish Router test event", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /avatar-router-state/{state}", func(w http.ResponseWriter, r *http.Request) {
		state := events.SessionState(r.PathValue("state"))
		switch state {
		case "disconnected":
			audit.cutWorkRead.Store(true)
		case events.Running, events.RequiresAction, events.Idle:
			audit.cutWorkRead.Store(false)
			if err := emitObserverEvent(r.Context(), boundary.Driver, router, "", events.StateUpdate{State: state}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		default:
			http.Error(w, "unknown fixture state", http.StatusBadRequest)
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
	endpoint := serveBrowserControls(t, mux, port)
	ctx, cancel := context.WithCancel(t.Context())
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		audit.pollOutbox(ctx, p.Endpoint, f.Token, sentID)
	}()
	t.Cleanup(func() {
		cancel()
		<-pollDone
		t.Logf("Observer audit released; Outbox polls=%d sent offers=%d controlled sends=%d", audit.polls.Load(), audit.offers.Load(), audit.sends.Load())
	})
	return endpoint
}

func serveBrowserControls(t *testing.T, mux *http.ServeMux, port string) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:"+port)
	require.NoError(t, err)
	control := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	done := make(chan error, 1)
	go func() { done <- control.Serve(listener) }()
	t.Cleanup(func() {
		require.NoError(t, control.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	endpoint := "http://" + listener.Addr().String()
	t.Logf("browser fixture listener %s", endpoint)
	return endpoint
}

func serveBrowserScenario(t *testing.T, scenario string) string {
	t.Helper()
	mux := http.NewServeMux()
	writeJSON := func(path string, value any) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		})
	}
	switch scenario {
	case "message-path":
		writeJSON("/message-path-fixture", map[string]string{"endpoint": seedMessagePathObserver(t, mux)})
	case "issue-block":
		seedIssueBlockObserver(t, mux)
	case "session-reuse":
		writeJSON("/session-reuse-fixture", seedObserverSessionReuse(t))
	case "native-chat":
		serveNativeChatFixture(t, mux)
	case "traces", "metrics", "disabled", "both":
		audit := &observerBrowserAudit{}
		otlp := audit.startWebOTLPReceivers(t)
		fixture := corefixture.New(t)
		if scenario == "metrics" {
			fixture.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
		}
		process := startBrowserCore(t, fixture, otlp.env(scenario == "traces" || scenario == "both", scenario == "metrics" || scenario == "both")...)
		if scenario == "metrics" {
			corefixture.WaitBinding(t, process, "router", "", "ready")
		}
		writeJSON("/web-telemetry-"+scenario, map[string]string{"endpoint": process.Endpoint})
		mux.HandleFunc("GET /web-telemetry", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"traces": audit.webTraces.Load(), "metrics": audit.webMetrics.Load(), "liveActive": audit.liveActive.Load(),
			})
		})
	default:
		t.Fatalf("unknown browser fixture scenario %q", scenario)
	}
	return serveBrowserControls(t, mux, "0")
}

const nativeChatMarker = "fixture-native-extension"

// Use its own Core and bindings so the native scenarios can change Session
// state and history without affecting the observer suite's shared records.
func serveNativeChatFixture(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	config, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, strings.Replace(string(config),
		"  ticket:\n", "  ticket:\n    disableNativeEvents: true\n", 1))
	p := startBrowserCore(t, f)
	t.Cleanup(func() {
		p.Stop(t, false)
		if strings.Contains(p.Stderr.String(), nativeChatMarker) {
			t.Error("Core logs contain native session JSON")
		}
	})
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("native-chat"))
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router),
		corefixture.NewRoute("native-chat", f.Dir, source))
	issue := corefixture.WaitBinding(t, p, "issue", route.Targets[0].IssueID, "ready")
	token := corefixture.RoleToken(t, f, issue)
	create := corefixture.TicketInput(f.Dir, "native-disabled")
	create.Template, create.Content = "review", corefixture.WorkContent("Review")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "create_ticket", create)
	ticket := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")

	mux.HandleFunc("GET /native-chat", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"endpoint": p.Endpoint, "issueId": issue.OwnerID, "issueBindingId": issue.ID,
			"ticketId": ticket.OwnerID, "ticketBindingId": ticket.ID,
		})
	})
	mux.HandleFunc("POST /native-chat/{mode}", func(w http.ResponseWriter, r *http.Request) {
		target := issue
		wantDisabled := r.PathValue("mode") == "disabled"
		if wantDisabled {
			target = ticket
		}
		if err := emitNativeChat(r.Context(), boundary, target, wantDisabled, f.Token, token); err != nil {
			http.Error(w, "could not publish native chat fixture", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func emitNativeChat(ctx context.Context, boundary *corefixture.RouteBoundary, binding sessionpkg.SessionBinding, wantDisabled bool, trigger, role string) error {
	session, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})
	if err != nil {
		return err
	}
	if session.Spec.DisableNativeEvents != wantDisabled {
		return errors.New("unexpected disableNativeEvents for fixture Session")
	}
	driver := boundary.Driver
	driver.Mu.Lock()
	source := driver.Sources[session.Status.NativeID]
	driver.Mu.Unlock()
	base := events.EventBase{SessionID: session.Status.NativeID, Namespace: binding.Namespace, SessionName: binding.Name}
	send := func(payload events.Payload) error {
		base.EventID, base.Time = uuid.NewString(), time.Now().UTC()
		event, err := events.NewEvent(base, payload, source)
		if err != nil {
			return err
		}
		return driver.Pipe.Send(ctx, event)
	}
	if !session.Spec.DisableNativeEvents {
		base.Native = &agent.NativeEvent{AgentType: "codex", Raw: fmt.Appendf(nil,
			`{"method":"%s","counter":900719925474099312345,"future":[null,{"trigger":"\u0061%s","role":"%s"},"原文\uD83D\uDE00"]}`,
			nativeChatMarker, trigger[1:], role)}
		if err := send(events.NativeEventPayload{Reason: agent.NativeEventUnsupported}); err != nil {
			return err
		}
		base.Native = &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(`{"type":"text","subtype":"completed","sequence":9223372036854775807}`)}
	}
	base.ItemID = uuid.NewString()
	if err := send(events.AgentMessage{MessageID: base.ItemID, Content: []events.ContentBlock{events.Text("Native fixture reply")}}); err != nil {
		return err
	}
	base.Native, base.ItemID = nil, ""
	base.EventID, base.Time = uuid.NewString(), time.Now().UTC()
	approval, err := events.NewEvent(base, events.InteractionRequested{
		Interaction: "native-fixture-approval", Blocking: true,
		Request: events.InteractionRequest{
			Kind: events.InteractionPermission,
			Options: []events.PermissionOption{{
				OptionID: "allow", Name: "Approve native fixture", Kind: events.PermissionAllow, Scope: events.PermissionScopeOnce,
			}},
		},
	}, source)
	if err != nil {
		return err
	}
	if err := driver.RequestInteraction(ctx, approval); err != nil {
		return err
	}
	return send(events.StateUpdate{State: events.RequiresAction})
}

func emitObserverMessage(ctx context.Context, driver *corefixture.RouteDriver, binding sessionpkg.SessionBinding, text string, stored bool) error {
	message := events.MessagePayload{MessageID: uuid.NewString(), Content: []events.ContentBlock{events.Text(text)}}
	var payload events.Payload = events.MessageChunk(message)
	if stored {
		payload = events.AgentMessage(message)
	}
	return emitObserverEvent(ctx, driver, binding, message.MessageID, payload)
}

func storeObserverMessage(t *testing.T, p *corefixture.Process, driver *corefixture.RouteDriver, binding sessionpkg.SessionBinding, text string) {
	t.Helper()
	require.NoError(t, emitObserverMessage(t.Context(), driver, binding, text, true))
	require.Eventually(t, func() bool {
		status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/session-bindings/"+binding.ID+"/history", "", nil)
		return status == http.StatusOK && strings.Contains(string(data), text)
	}, 5*time.Second, 25*time.Millisecond)
}

func emitObserverEvent(ctx context.Context, driver *corefixture.RouteDriver, binding sessionpkg.SessionBinding, itemID string, payload events.Payload) error {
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
	receiver, _ := corefixture.OTLPReceiver(t, "")
	p := startBrowserCore(t, f, corefixture.TraceTestEnv(receiver.URL)...)
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	message := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput("reuse-ticket-session", "reuse-ticket-session"))
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("reuse-ticket-session", f.Dir, message))
	issue := corefixture.WaitBinding(t, p, "issue", route.Targets[0].IssueID, "ready")
	issueToken := corefixture.RoleToken(t, f, issue)
	create := corefixture.TicketInput(f.Dir, "reuse-ticket-session")
	create.Title, create.Content = "Resume the sample Ticket Session", corefixture.WorkContent("Resume")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", create)
	original := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, original.StartEventID, "sent")
	state := events.Idle
	require.NoError(t, emitObserverEvent(t.Context(), boundary.Driver, original, "", events.StateUpdate{State: state}))
	require.Eventually(t, func() bool {
		session, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: original.Namespace, Name: original.Name})
		return err == nil && session.Status.State == events.Idle
	}, 5*time.Second, 25*time.Millisecond)
	const stored = "Session history recorded before Ticket reopen"
	storeObserverMessage(t, p, boundary.Driver, original, stored)
	oldReply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, original), "reply_issue", ticketpkg.ReplyIssueRequest{
		OperationID: "before-reuse", Content: corefixture.MarkdownReply("Reply before Session reuse"),
	})
	canceled := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "cancel_ticket", corefixture.TicketLifecycle("cancel-reuse", work.Ticket))
	corefixture.WaitObservedStop(t, p, "session-bindings", original.ID)
	settled := corefixture.RecoverRoleBinding(t, p, operatorFile, corefixture.RecoveryFor("settle-reuse", "settle", original.ID))
	require.True(t, settled.Close.Reusable)
	started := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "reopen_ticket", corefixture.StartRequest("start-reuse", canceled.Ticket))
	current := corefixture.WaitBinding(t, p, "ticket", started.SessionBinding.ID, "ready")
	require.Equal(t, original.ID, current.ID)
	require.Equal(t, original.SessionID, current.SessionID)
	require.Equal(t, original.Namespace+"/"+original.Name, current.Namespace+"/"+current.Name)
	corefixture.WaitWorkEvent(t, p, current.StartEventID, "sent")
	const continued = "Session history recorded only after Ticket reopen"
	storeObserverMessage(t, p, boundary.Driver, current, continued)
	newReply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, current), "reply_issue", ticketpkg.ReplyIssueRequest{
		OperationID: "after-reuse", Content: corefixture.MarkdownReply("Reply after Session reuse"),
	})
	return map[string]string{
		"endpoint": p.Endpoint, "ticketId": work.Ticket.ID, "originalSessionBindingId": original.ID, "currentSessionBindingId": current.ID,
		"originalReplyId": oldReply.EventID, "currentReplyId": newReply.EventID, "retainedHistory": stored, "continuedHistory": continued,
	}
}
