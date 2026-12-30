package core_test

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type observerTrace struct {
	TraceID string `json:"traceId"`
	Phase   string `json:"phase"`
}

func spanLinksTrace(span *tracepb.Span, traceID string) bool {
	for _, link := range span.GetLinks() {
		if hex.EncodeToString(link.GetTraceId()) == traceID {
			return true
		}
	}
	return false
}

func observedTraces(t *testing.T, p *corefixture.Process, collection, id string) []observerTrace {
	t.Helper()
	status, body := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/"+collection+"/"+id+"?trace=true", "", nil)
	require.Equal(t, http.StatusOK, status, string(body))
	for _, key := range []string{`"traceparent"`, `"tracestate"`, `"spanId"`, `"baggage"`} {
		require.NotContains(t, string(body), key)
	}
	var detail struct {
		Associations []observerTrace `json:"traceAssociations"`
	}
	require.NoError(t, json.Unmarshal(body, &detail))
	return detail.Associations
}

func TestTraceAssociationsOnCurrentSchema(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	historical := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("before-tracing"))
	p.Stop(t, false)

	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?mode=ro&_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	checkSchema := func(traceTablePresent bool) {
		t.Helper()
		var schemaVersion int
		require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&schemaVersion))
		require.Equal(t, currentCoreSchemaVersion, schemaVersion)
		assertCoreSchemaTables(t, db, traceTablePresent)
	}
	checkSchema(false)

	receiver, _ := corefixture.OTLPReceiver(t, "")
	p = f.Start(corefixture.TraceTestEnv(receiver.URL)...)
	require.Empty(t, observedTraces(t, p, "trigger-messages", historical.MessageID))
	saved := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("after-tracing"))
	original := observedTraces(t, p, "trigger-messages", saved.MessageID)
	require.Len(t, original, 1)
	require.Equal(t, "admission", original[0].Phase)
	checkSchema(true)
	var persisted string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT traceparent FROM trace_associations WHERE collection='messages' AND object_id=?", saved.MessageID).Scan(&persisted))
	require.Contains(t, persisted, original[0].TraceID)
	p.Stop(t, false)

	p = f.Start()
	checkSchema(true)
	replay := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("after-tracing"))
	require.True(t, replay.Duplicate)
	require.Equal(t, saved.MessageID, replay.MessageID)
	require.Equal(t, original, observedTraces(t, p, "trigger-messages", saved.MessageID))
	untraced := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("after-disabling"))
	require.Empty(t, observedTraces(t, p, "trigger-messages", untraced.MessageID))
}

func TestTraceAssociationsRestartEvent(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	var drop atomic.Bool
	drop.Store(true)
	var dropped atomic.Int32
	retryBoundary := &corefixture.RouteBoundary{URL: corefixture.DropRPCResponse(t, boundary.URL, func(method string) bool {
		return method == "session/prompt" && drop.Swap(false)
	}, func() { dropped.Add(1) })}

	receiver, spans := corefixture.OTLPReceiver(t, os.Getenv("SUPERAGENT_ACCEPTANCE_OTLP_ENDPOINT"))
	env := append(corefixture.TraceTestEnv(receiver.URL), "OTEL_METRICS_EXPORTER=otlp", "OTEL_METRIC_EXPORT_INTERVAL=150")

	f := corefixture.New(t)
	config := f.ExecutionWithUnavailableMassd()
	p := f.Start(env...)
	inputs := []model.SubmitTriggerMessageRequest{corefixture.TriggerInput("durable-first"), corefixture.TriggerInput("durable-second")}
	var receipts []model.Receipt
	for _, record := range inputs {
		receipts = append(receipts, corefixture.SubmitTriggerInput(t, p, f, record))
	}
	first, second := receipts[0], receipts[1]
	require.Empty(t, corefixture.WaitWorkEvent(t, p, first.EventID, "pending").SentAt)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, second.EventID, "pending").SentAt)

	links := make(map[string]string)
	for _, receipt := range receipts {
		admission := observedTraces(t, p, "trigger-messages", receipt.MessageID)
		require.Len(t, admission, 1)
		require.Equal(t, "admission", admission[0].Phase)
		require.Equal(t, []observerTrace{{TraceID: admission[0].TraceID, Phase: "enqueue"}},
			observedTraces(t, p, "internal-events", receipt.EventID))
		links[admission[0].TraceID] = receipt.MessageID
	}
	require.Len(t, links, 2)
	require.True(t, corefixture.SubmitTriggerInput(t, p, f, inputs[0]).Duplicate)
	current := observedTraces(t, p, "trigger-messages", first.MessageID)
	require.Len(t, current, 1)
	require.Equal(t, first.MessageID, links[current[0].TraceID])
	p.Stop(t, false)

	f.SwitchMassd(config, retryBoundary.URL)
	p = f.Start(env...)
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	for _, receipt := range receipts {
		require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, receipt.EventID, "sent").SentAt)
	}
	p.Stop(t, false)
	require.EqualValues(t, 1, dropped.Load(), "successful MASS Prompt responses dropped")
	nativeID := boundary.NativeID(t, router.SessionID)
	boundary.Driver.Mu.Lock()
	targetCount := len(boundary.Driver.Inputs)
	attempted := append([]runtime.Input(nil), boundary.Driver.Inputs[nativeID]...)
	boundary.Driver.Mu.Unlock()
	require.Equal(t, 1, targetCount, "MASS Prompt targets")
	require.Len(t, attempted, 1, "the reconciliation dispatch must not resubmit the native batch")
	db := issueRecoveryDB(t, f)
	for _, receipt := range receipts {
		require.Equal(t, attempted[0].InputID, requireInputEvidenceSettlement(t, db, receipt.EventID, router))
	}
	require.NotEmpty(t, attempted[0].Content)
	require.NotNil(t, attempted[0].Content[0].Text)
	decodeInternalBatch(t, nativeSubmitCall{text: attempted[0].Content[0].Text.Text}, first.EventID, second.EventID)
	admissions := make(map[string]string)
	for _, span := range spans() {
		traceID, spanID := hex.EncodeToString(span.GetTraceId()), hex.EncodeToString(span.GetSpanId())
		if span.GetName() == "superagent.message.admit" && links[traceID] != "" {
			admissions[traceID] = spanID
			t.Logf("message=%s admission_trace_id=%s admission_span_id=%s", links[traceID], traceID, spanID)
		}
	}
	require.Len(t, admissions, 2)
	var attempts int
	var largestBatch int64
	var lostReceipt bool
	delivered := make(map[string]bool)
	for _, span := range spans() {
		if span.GetName() != "superagent.internal_event.dispatch" {
			continue
		}
		attempts++
		require.Empty(t, span.GetParentSpanId(), "queued work starts its own trace")
		var outcome string
		var batchSize int64
		for _, attribute := range span.GetAttributes() {
			switch attribute.GetKey() {
			case "superagent.outcome":
				outcome = attribute.GetValue().GetStringValue()
			case "superagent.event.batch.size":
				batchSize = attribute.GetValue().GetIntValue()
			}
		}
		require.NotEmpty(t, span.GetLinks())
		require.Len(t, span.GetLinks(), int(batchSize))
		largestBatch = max(largestBatch, batchSize)
		if outcome == "unknown" {
			lostReceipt = true
		}
		for _, link := range span.GetLinks() {
			traceID := hex.EncodeToString(link.GetTraceId())
			require.NotEmpty(t, admissions[traceID])
			require.Equal(t, admissions[traceID], hex.EncodeToString(link.GetSpanId()))
			if outcome == "delivered" {
				delivered[traceID] = true
			}
		}
		t.Logf("dispatch_trace_id=%x dispatch_span_id=%x outcome=%s batch_size=%d", span.GetTraceId(), span.GetSpanId(), outcome, batchSize)
	}
	require.GreaterOrEqual(t, attempts, 2, "one simulated lost receipt must retry")
	require.True(t, lostReceipt, "first dispatch receipt was lost")
	require.EqualValues(t, 2, largestBatch, "the two admissions must be linked in one batch")
	require.Len(t, delivered, 2)
}

func TestTraceAssociationsSingleEventParent(t *testing.T) {
	receiver, spans := corefixture.OTLPReceiver(t, "")
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start(corefixture.TraceTestEnv(receiver.URL)...)
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("single-trace"))
	waitInternalEvent(t, f, source.EventID, "sent")
	route := struct {
		routing.RouteRequest
		TriggerEventID string `json:"triggerEventId"`
	}{corefixture.NewRoute("single-trace", f.Dir, source), source.EventID}
	decision := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", route)
	target := decision.Targets[0]
	internalEvent := target.EventIDs[source.MessageID]
	waitInternalEvent(t, f, internalEvent, "sent")

	issue := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "issue", target.IssueID, "ready"))
	create := struct {
		ticketpkg.CreateTicketRequest
		TriggerEventID string `json:"triggerEventId,omitempty"`
	}{corefixture.TicketInput(f.Dir, "ticket-trace"), source.EventID}
	mcpWorkError(t, issue, "create_ticket", "not_found", create)
	create.TriggerEventID = internalEvent
	created := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	replay := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create.CreateTicketRequest)
	require.Equal(t, created, replay, "trace metadata does not change the operation's business digest")
	p.Stop(t, false)

	byID := make(map[string]*tracepb.Span)
	for _, span := range spans() {
		byID[hex.EncodeToString(span.GetSpanId())] = span
	}
	// Export order can differ from parent order and a replay emits a separate span.
	var ticket *tracepb.Span
	for _, span := range spans() {
		httpSpan := byID[hex.EncodeToString(span.GetParentSpanId())]
		if span.GetName() == "superagent.ticket.create" && httpSpan != nil && len(httpSpan.GetParentSpanId()) > 0 {
			ticket = span
		}
	}
	require.NotNil(t, ticket)
	for _, name := range []string{
		"POST /apis/mcp/issue", "superagent.internal_event.dispatch", "superagent.routing.decide",
		"POST /apis/mcp/router", "superagent.internal_event.dispatch", "superagent.message.admit",
		"POST /apis/core/v1/trigger-messages",
	} {
		parent := byID[hex.EncodeToString(ticket.GetParentSpanId())]
		require.NotNil(t, parent, "missing parent %s of %s", name, ticket.GetName())
		require.Equal(t, name, parent.GetName())
		require.Equal(t, ticket.GetTraceId(), parent.GetTraceId())
		ticket = parent
	}
	require.Empty(t, ticket.GetParentSpanId())
}
