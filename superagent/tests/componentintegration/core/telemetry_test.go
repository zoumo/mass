package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestCoreTelemetryHTTP(t *testing.T) {
	f := corefixture.New(t)
	f.SeedToken("triggers.token", f.Token)
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	reader := sdkmetric.NewManualReader()
	metrics := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		require.NoError(t, traces.Shutdown(context.Background()))
		require.NoError(t, metrics.Shutdown(context.Background()))
	})
	f.ExecutionWithUnavailableMassd()
	cfg, err := coreserver.LoadConfig(f.Config)
	require.NoError(t, err)
	server, err := coreserver.StartWithContext(t.Context(), cfg, coreserver.TelemetryOptions{Traces: traces, Metrics: metrics})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- server.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, server.Shutdown(ctx))
		require.NoError(t, <-done)
	})

	const (
		traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
		parent  = "00f067aa0ba902b7"
		secret  = "private-example"
	)
	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	request := func(method, path, origin, traceparent string, body []byte) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.Endpoint()+path, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+f.Token)
		corefixture.SetTriggerHeaders(req, corefixture.TriggerSource)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		req.Header.Set("Traceparent", traceparent)
		req.Header.Set("Tracestate", "vendor="+secret)
		req.Header.Set("Baggage", "key="+secret)
		response, err := client.Do(req)
		require.NoError(t, err)
		return response
	}
	body, err := json.Marshal(corefixture.TriggerInput(secret))
	require.NoError(t, err)
	response := request(http.MethodPost, "/apis/core/v1/trigger-messages", "http://foreign.invalid", "00-"+traceID+"-"+parent+"-01", body)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	require.NoError(t, response.Body.Close())
	httpSpans := func() []sdktrace.ReadOnlySpan {
		var spans []sdktrace.ReadOnlySpan
		for _, span := range recorder.Ended() {
			if span.Name() != "superagent.session_binding.prepare" {
				spans = append(spans, span)
			}
		}
		return spans
	}
	require.Empty(t, httpSpans())

	for _, sampled := range []string{"01", "00"} {
		response = request(http.MethodPost, "/apis/core/v1/trigger-messages?ignored="+secret, server.Endpoint(), "00-"+traceID+"-"+parent+"-"+sampled, body)
		require.Equal(t, http.StatusOK, response.StatusCode)
		var receipt model.Receipt
		require.NoError(t, json.NewDecoder(response.Body).Decode(&receipt))
		require.NoError(t, response.Body.Close())
		require.Equal(t, sampled == "00", receipt.Duplicate)
	}
	response = request(http.MethodGet, "/apis/core/v1/trigger-messages/"+secret, "", "invalid", nil)
	require.Equal(t, http.StatusNotFound, response.StatusCode)
	require.NoError(t, response.Body.Close())

	require.Eventually(t, func() bool { return len(httpSpans()) == 3 }, time.Second, time.Millisecond)
	spans := make(map[string]sdktrace.ReadOnlySpan)
	for _, span := range httpSpans() {
		spans[span.Name()] = span
		require.NotContains(t, span.Name(), secret)
		require.Empty(t, span.SpanContext().TraceState().String())
		for _, attr := range span.Attributes() {
			require.NotContains(t, attr.Value.String(), secret)
			require.NotContains(t, attr.Value.String(), f.Token)
		}
	}
	serverSpan := spans["POST /apis/core/v1/trigger-messages"]
	operation := spans["superagent.message.admit"]
	require.NotNil(t, serverSpan)
	require.NotNil(t, operation)
	require.Equal(t, trace.SpanKindServer, serverSpan.SpanKind())
	require.Equal(t, parent, serverSpan.Parent().SpanID().String())
	require.Equal(t, traceID, serverSpan.SpanContext().TraceID().String())
	require.Equal(t, serverSpan.SpanContext(), operation.Parent())
	require.NotNil(t, spans["GET /apis/core/v1/trigger-messages/{messageId}"])
	require.False(t, spans["GET /apis/core/v1/trigger-messages/{messageId}"].Parent().IsValid())

	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	outcomes := map[string]uint64{}
	queueDepths := 0
	var requests uint64
	for _, scope := range collected.ScopeMetrics {
		for _, sample := range scope.Metrics {
			switch sample.Name {
			case "http.server.request.duration":
				for _, point := range sample.Data.(metricdata.Histogram[float64]).DataPoints {
					requests += point.Count
					require.NotContains(t, point.Attributes.Encoded(attribute.DefaultEncoder()), secret)
				}
			case "superagent.core.operation.duration":
				for _, point := range sample.Data.(metricdata.Histogram[float64]).DataPoints {
					operation, _ := point.Attributes.Value(attribute.Key("superagent.operation"))
					if operation.AsString() != "message.admit" {
						continue
					}
					outcome, ok := point.Attributes.Value(attribute.Key("superagent.outcome"))
					require.True(t, ok)
					outcomes[outcome.AsString()] += point.Count
					require.NotContains(t, point.Attributes.Encoded(attribute.DefaultEncoder()), "superagent.message.id")
				}
			case "superagent.core.queue.depth":
				queueDepths = len(sample.Data.(metricdata.Gauge[int64]).DataPoints)
			}
		}
	}
	require.Equal(t, uint64(3), requests)
	require.Equal(t, map[string]uint64{"accepted": 1, "duplicate": 1}, outcomes)
	require.Equal(t, 2, queueDepths)
}

func TestCoreTelemetryExporterUnavailable(t *testing.T) {
	var exports atomic.Int32
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		exports.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)
	f := corefixture.New(t)
	p := f.Start("OTEL_TRACES_EXPORTER=otlp", "OTEL_METRICS_EXPORTER=otlp",
		"OTEL_EXPORTER_OTLP_ENDPOINT="+unavailable.URL, "OTEL_BSP_SCHEDULE_DELAY=1", "OTEL_METRIC_EXPORT_INTERVAL=5")
	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("collector-unavailable"))
	require.Equal(t, "accepted", receipt.Status)
	started := time.Now()
	p.Stop(t, false)
	require.Less(t, time.Since(started), 8*time.Second)
	require.Positive(t, exports.Load())
}

func TestCoreMCPEndpointTelemetry(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.Token = `mcp-source-test-secret-"quoted"-\escaped`
	f.SeedToken("triggers.token", f.Token)
	f.ConfigureExecution(boundary.URL)
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	reader := sdkmetric.NewManualReader()
	metrics := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		require.NoError(t, traces.Shutdown(context.Background()))
		require.NoError(t, metrics.Shutdown(context.Background()))
	})
	cfg, err := coreserver.LoadConfig(f.Config)
	require.NoError(t, err)
	server, err := coreserver.StartWithContext(t.Context(), cfg, coreserver.TelemetryOptions{Traces: traces, Metrics: metrics})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- server.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, server.Shutdown(ctx))
		require.NoError(t, <-done)
	})
	p := &corefixture.Process{Endpoint: server.Endpoint()}
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	routerToken := corefixture.RoleToken(t, f, router)
	incoming := corefixture.TriggerInput("http-mcp")
	incoming.Message.Content[0].Text.Text = "Original input with protected source text " + f.Token
	message := corefixture.SubmitTriggerInput(t, p, f, incoming)
	decision := corefixture.Decide(t, p, routerToken, corefixture.NewRoute("http-mcp", f.Dir, message))
	issueID := decision.Targets[0].IssueID
	issue := corefixture.WaitBinding(t, p, "issue", issueID, "ready")
	issueToken := corefixture.RoleToken(t, f, issue)
	start := corefixture.TicketInput(f.Dir, "http-mcp-ticket")
	start.Content = corefixture.WorkContent("Run the checks and record exact output.")
	fenced := start
	fenced.Title = "This title must not be committed"
	mismatch, err := corefixture.NewMCPToolRequest(t.Context(), p.Endpoint, issueToken, "create_ticket", fenced)
	require.NoError(t, err)
	mismatch.Header.Set("Mcp-Name", "get_issue")
	rejectedStatus, rejectedBody := corefixture.SendMCPRequest(t, mismatch)
	require.Equal(t, http.StatusBadRequest, rejectedStatus, string(rejectedBody))
	rejection := corefixture.DecodeMCPResponse(t, rejectedBody, "1")
	require.NotNil(t, rejection.Error)
	require.Equal(t, mcp.CodeHeaderMismatch, rejection.Error.Code)
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", start)
	require.Equal(t, start.Title, work.Ticket.Title)
	retried := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", start)
	require.Equal(t, work.Ticket.ID, retried.Ticket.ID)
	ticketBinding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	ticketToken := corefixture.RoleToken(t, f, ticketBinding)

	call := func(token, method string, id, params any) (int, []byte) {
		t.Helper()
		role := "issue"
		if token == ticketToken {
			role = "ticket"
		}
		req, err := corefixture.NewMCPRequestAt(t.Context(), p.Endpoint+"/apis/mcp/"+role, token, method, id, params)
		require.NoError(t, err)
		return corefixture.SendMCPRequest(t, req)
	}
	for _, check := range []struct {
		token, role string
		tools       []string
	}{
		{routerToken, "router", []string{
			"get_internal_event", "list_internal_events", "get_trigger_message", "list_trigger_messages", "reply_trigger_message", "get_issue", "list_issues", "route_trigger_messages", "ignore_trigger_messages",
		}},
		{issueToken, "issue", []string{
			"get_internal_event", "list_internal_events", "register_pull_requests", "get_trigger_message", "list_trigger_messages", "reply_trigger_message", "get_issue", "retitle_issue", "update_issue_summary", "update_issue_block", "complete_issue", "cancel_issue", "reopen_issue",
			"create_ticket", "get_ticket", "list_tickets", "send_to_ticket", "supplement_ticket", "block_ticket", "complete_ticket", "cancel_ticket", "reopen_ticket", "unsubscribe_thread", "decline_trigger_message",
			"create_scheduled_task", "get_scheduled_task", "update_scheduled_task", "delete_scheduled_task",
		}},
		{ticketToken, "ticket", []string{
			"get_internal_event", "list_internal_events", "register_pull_requests", "get_ticket", "get_trigger_message", "reply_issue",
		}},
	} {
		identity := discoverMCP(t, p.Endpoint, check.token)
		var binding sessionpkg.SessionBinding
		require.NoError(t, json.Unmarshal(identity, &binding))
		require.Equal(t, check.role, binding.Role)
		req, err := corefixture.NewMCPRequest(t.Context(), p.Endpoint, check.token, "tools/list", -9007199254740993, nil)
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		status, body := corefixture.SendMCPRequest(t, req)
		require.Equal(t, http.StatusOK, status)
		response := corefixture.DecodeMCPResponse(t, body, "-9007199254740993")
		require.Equal(t, "-9007199254740993", string(response.ID))
		require.Nil(t, response.Error)
		var listed struct {
			ResultType string `json:"resultType"`
			Tools      []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
		}
		require.NoError(t, json.Unmarshal(response.Result, &listed))
		require.Equal(t, "complete", listed.ResultType)
		names := make([]string, 0, len(listed.Tools))
		for _, tool := range listed.Tools {
			names = append(names, tool.Name)
			require.NotEmpty(t, tool.Description, tool.Name)
			require.Contains(t, string(tool.InputSchema), `"type":"object"`, tool.Name)
			if tool.Name == "route_trigger_messages" {
				var schema struct {
					Properties map[string]map[string]json.RawMessage `json:"properties"`
				}
				require.NoError(t, json.Unmarshal(tool.InputSchema, &schema))
				require.JSONEq(t, "1", string(schema.Properties["targets"]["minItems"]))
			}
		}
		require.Equal(t, check.tools, names)
		for _, tool := range listed.Tools[:2] {
			var schema struct {
				Properties           map[string]json.RawMessage `json:"properties"`
				Required             []string                   `json:"required"`
				AdditionalProperties bool                       `json:"additionalProperties"`
			}
			require.NoError(t, json.Unmarshal(tool.InputSchema, &schema))
			require.False(t, schema.AdditionalProperties)
			require.Contains(t, schema.Properties, "ticketId")
			if tool.Name == "get_internal_event" {
				var eventID map[string]any
				require.NoError(t, json.Unmarshal(schema.Properties["event_id"], &eventID))
				require.NotEmpty(t, eventID["description"])
				delete(eventID, "description")
				require.Equal(t, map[string]any{"type": "string", "minLength": float64(1)}, eventID)
				require.Equal(t, []string{"event_id"}, schema.Required)
			} else {
				require.Contains(t, schema.Properties, "issueId")
				require.Contains(t, schema.Properties, "cursor")
				require.Contains(t, schema.Properties, "limit")
				require.Empty(t, schema.Required)
			}
		}
	}
	status, body := call(issueToken, "notifications/initialized", nil, nil)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(body), "Invalid Request")
	status, body = call(issueToken, "ping", json.RawMessage(`1.5`), nil)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(body), "Invalid Request")
	status, _ = corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/mcp/issue", issueToken, nil)
	require.Equal(t, http.StatusMethodNotAllowed, status)
	status, _ = corefixture.Request(t, http.MethodPost, p.Endpoint, "/v1/role/issue_query", issueToken, struct{}{})
	require.Equal(t, http.StatusNotFound, status)

	args := map[string]any{"name": "get_issue", "arguments": struct{}{}}
	status, _ = call(f.Token, "tools/call", 1, args)
	require.Equal(t, http.StatusUnauthorized, status)
	status, body = call(issueToken, "tools/call", 2, args)
	require.Equal(t, http.StatusOK, status)
	response := corefixture.DecodeMCPResponse(t, body, "2")
	require.Nil(t, response.Error)
	var result struct {
		ResultType        string         `json:"resultType"`
		StructuredContent issuepkg.Issue `json:"structuredContent"`
		IsError           *bool          `json:"isError"`
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(response.Result, &result))
	require.Equal(t, "complete", result.ResultType)
	require.NotNil(t, result.IsError)
	require.False(t, *result.IsError)
	require.Equal(t, issueID, result.StructuredContent.ID)
	require.Len(t, result.Content, 1)
	require.Equal(t, "text", result.Content[0].Type)
	require.Contains(t, result.Content[0].Text, issueID)

	status, body = call(issueToken, "tools/call", "redaction", map[string]any{
		"name": "get_trigger_message", "arguments": map[string]string{"messageId": message.MessageID},
	})
	require.Equal(t, http.StatusOK, status)
	response = corefixture.DecodeMCPResponse(t, body, `"redaction"`)
	require.Nil(t, response.Error)
	var redacted struct {
		StructuredContent json.RawMessage `json:"structuredContent"`
		Content           []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(response.Result, &redacted))
	require.Contains(t, string(redacted.StructuredContent), "[redacted]")
	require.Len(t, redacted.Content, 1)
	require.JSONEq(t, string(redacted.StructuredContent), redacted.Content[0].Text)

	status, body = call(ticketToken, "tools/call", 3, map[string]string{"name": "get_ticket"})
	require.Equal(t, http.StatusOK, status)
	response = corefixture.DecodeMCPResponse(t, body, "3")
	require.Nil(t, response.Error)
	require.Contains(t, string(response.Result), work.Ticket.ID)
	status, body = call(issueToken, "tools/call", 4, map[string]string{"name": "route_trigger_messages"})
	require.Equal(t, http.StatusOK, status)
	response = corefixture.DecodeMCPResponse(t, body, "4")
	require.NotNil(t, response.Error)
	require.Equal(t, "forbidden", response.Error.Data.Code)
	const unknown = "private-tool-from-untrusted-input"
	status, body = call(issueToken, "tools/call", 5, map[string]string{"name": unknown})
	require.Equal(t, http.StatusOK, status)
	response = corefixture.DecodeMCPResponse(t, body, "5")
	require.NotNil(t, response.Error)
	require.Equal(t, "forbidden", response.Error.Data.Code)
	status, body = call(issueToken, "tools/call", 6, map[string]any{
		"name": "get_issue", "arguments": map[string]string{"role": "forged"},
	})
	require.Equal(t, http.StatusOK, status)
	response = corefixture.DecodeMCPResponse(t, body, "6")
	require.Nil(t, response.Error)
	var failure corefixture.MCPTestToolResult
	require.NoError(t, json.Unmarshal(response.Result, &failure))
	require.Equal(t, "invalid_argument", corefixture.DecodeMCPToolError(t, failure).Code)
	var failureContent struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(response.Result, &failureContent))
	require.Len(t, failureContent.Content, 1)
	require.Equal(t, "text", failureContent.Content[0].Type)
	require.JSONEq(t, string(failure.StructuredContent), failureContent.Content[0].Text)

	wanted := map[[3]string]uint64{
		{"router", "route_trigger_messages", "ok"}:       1,
		{"issue", "create_ticket", "ok"}:                 2,
		{"issue", "get_trigger_message", "ok"}:           1,
		{"issue", "get_issue", "ok"}:                     1,
		{"ticket", "get_ticket", "ok"}:                   1,
		{"issue", "route_trigger_messages", "forbidden"}: 1,
		{"issue", "_unknown", "forbidden"}:               1,
		{"issue", "get_issue", "invalid_argument"}:       1,
	}
	key := func(attrs attribute.Set) [3]string {
		role, _ := attrs.Value("superagent.role")
		tool, _ := attrs.Value("superagent.tool")
		outcome, _ := attrs.Value("superagent.outcome")
		return [3]string{role.AsString(), tool.AsString(), outcome.AsString()}
	}
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	recorded := map[[3]string]uint64{}
	for _, scope := range collected.ScopeMetrics {
		for _, sample := range scope.Metrics {
			if sample.Name != "superagent.mcp.tool.duration" {
				continue
			}
			for _, point := range sample.Data.(metricdata.Histogram[float64]).DataPoints {
				require.Positive(t, point.Sum)
				require.Equal(t, 3, point.Attributes.Len())
				recorded[key(point.Attributes)] += point.Count
			}
		}
	}
	require.Equal(t, wanted, recorded)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		spans := map[[3]string]uint64{}
		for _, span := range recorder.Ended() {
			if !strings.HasPrefix(span.Name(), "POST /apis/mcp/") {
				continue
			}
			attrs := attribute.NewSet(span.Attributes()...)
			labels := key(attrs)
			if labels[1] == "" {
				continue
			}
			assert.Equal(c, "POST /apis/mcp/"+labels[0], span.Name())
			assert.NotContains(c, attrs.Encoded(attribute.DefaultEncoder()), unknown)
			gotID, ok := attrs.Value("superagent.issue.id")
			if labels[0] == "router" {
				assert.False(c, ok)
			} else {
				assert.Equal(c, issueID, gotID.AsString())
			}
			if labels[1] == "create_ticket" {
				ticket, _ := attrs.Value("superagent.target.ticket.id")
				assert.Equal(c, work.Ticket.ID, ticket.AsString())
			}
			spans[labels]++
		}
		assert.Equal(c, wanted, spans)
	}, time.Second, time.Millisecond)
}

func TestMCPMutationTelemetryByAuthenticatedCaller(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.SeedToken("triggers.token", f.Token)
	f.ConfigureExecution(boundary.URL)
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	reader := sdkmetric.NewManualReader()
	metrics := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		require.NoError(t, traces.Shutdown(context.Background()))
		require.NoError(t, metrics.Shutdown(context.Background()))
	})
	cfg, err := coreserver.LoadConfig(f.Config)
	require.NoError(t, err)
	server, err := coreserver.StartWithContext(t.Context(), cfg, coreserver.TelemetryOptions{Traces: traces, Metrics: metrics})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- server.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, server.Shutdown(ctx))
		require.NoError(t, <-done)
	})
	p := &corefixture.Process{Endpoint: server.Endpoint()}
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	message := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("usage-by-caller"))
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("usage-route", f.Dir, message))
	issueID := decision.Targets[0].IssueID
	issueToken := corefixture.RoleToken(t, f, corefixture.WaitBinding(t, p, "issue", issueID, "ready"))
	issueEvent := corefixture.WaitDelivered(t, p, message.MessageID, "issue", issueID)
	start := corefixture.TicketInput(f.Dir, "usage-ticket")
	start.Content = corefixture.WorkContent("Run the checks and record exact output.")
	created := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", start)
	ticket := created.Ticket
	ticketBinding := corefixture.WaitBinding(t, p, "ticket", created.SessionBinding.ID, "ready")
	ticketToken := corefixture.RoleToken(t, f, ticketBinding)
	target := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", corefixture.TicketInput(f.Dir, "history-target"))
	for _, token := range []string{issueToken, ticketToken, corefixture.RoleToken(t, f, router)} {
		corefixture.RoleCall(t, p, token, "list_internal_events", map[string]string{"ticketId": target.Ticket.ID})
	}
	corefixture.RoleCall(t, p, issueToken, "get_internal_event", map[string]string{"event_id": issueEvent, "ticketId": target.Ticket.ID})
	missingStatus, missingBody := corefixture.RequestMCPTool(t, p.Endpoint, "list_internal_events", issueToken, map[string]string{"ticketId": "missing"})
	errorCode(t, missingStatus, missingBody, http.StatusNotFound, "not_found")
	issueArgs := map[string]any{
		"operationId": "issue-edit", "ticketId": ticket.ID, "expectedRevision": ticket.Revision,
		"content": corefixture.MarkdownReply("Additional context"), "triggerEventId": issueEvent,
	}
	issueEdit := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "supplement_ticket", issueArgs)
	corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, ticketToken, "reply_issue", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("Verified")})
	require.Equal(t, issueEdit, corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "supplement_ticket", issueArgs))
	issueArgs["operationId"] = "stale-edit"
	status, body := corefixture.RequestMCPTool(t, p.Endpoint, "supplement_ticket", issueToken, issueArgs)
	errorCode(t, status, body, http.StatusConflict, "conflict")
	tracked := func(tool string) bool {
		return tool == "supplement_ticket" || tool == "reply_issue" || tool == "list_internal_events" || tool == "get_internal_event"
	}
	labels := func(attrs attribute.Set) [3]string {
		role, _ := attrs.Value("superagent.role")
		outcome, _ := attrs.Value("superagent.outcome")
		action, _ := attrs.Value("superagent.tool")
		return [3]string{role.AsString(), outcome.AsString(), action.AsString()}
	}
	wanted := map[[3]string]uint64{
		{"issue", "ok", "supplement_ticket"}:           2,
		{"issue", "conflict", "supplement_ticket"}:     1,
		{"ticket", "ok", "reply_issue"}:                1,
		{"issue", "ok", "list_internal_events"}:        1,
		{"ticket", "ok", "list_internal_events"}:       1,
		{"router", "ok", "list_internal_events"}:       1,
		{"issue", "not_found", "list_internal_events"}: 1,
		{"issue", "ok", "get_internal_event"}:          1,
	}
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	recorded := map[[3]string]uint64{}
	for _, scope := range collected.ScopeMetrics {
		for _, sample := range scope.Metrics {
			if sample.Name != "superagent.mcp.tool.duration" {
				continue
			}
			for _, point := range sample.Data.(metricdata.Histogram[float64]).DataPoints {
				key := labels(point.Attributes)
				if tracked(key[2]) {
					require.Positive(t, point.Sum)
					require.Equal(t, 3, point.Attributes.Len())
					recorded[key] += point.Count
				}
			}
		}
	}
	require.Equal(t, wanted, recorded)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		recorded := map[[3]string]uint64{}
		for _, span := range recorder.Ended() {
			if !strings.HasPrefix(span.Name(), "POST /apis/mcp/") {
				continue
			}
			attrs := attribute.NewSet(span.Attributes()...)
			key := labels(attrs)
			role, outcome, tool := key[0], key[1], key[2]
			if !tracked(tool) {
				continue
			}
			assert.Equal(c, "POST /apis/mcp/"+role, span.Name())
			recorded[key]++
			want := map[attribute.Key]string{}
			switch role {
			case "router":
				assert.False(c, attrs.HasValue("superagent.issue.id"))
			case "issue":
				want["superagent.issue.id"] = issueID
				want["superagent.caller.id"] = issueID
			case "ticket":
				want["superagent.issue.id"] = issueID
				want["superagent.caller.id"] = ticket.ID
				want["superagent.ticket.id"] = ticket.ID
				want["superagent.session_binding.id"] = ticketBinding.ID
			}
			switch {
			case tool == "supplement_ticket":
				want["superagent.event.id"] = issueEvent
				want["superagent.target.ticket.id"] = ticket.ID
				assert.True(c, span.Parent().IsValid())
				assert.Equal(c, span.Parent().TraceID(), span.SpanContext().TraceID())
			case tool == "list_internal_events" && outcome == "ok":
				want["superagent.target.ticket.id"] = target.Ticket.ID
			default:
				assert.False(c, attrs.HasValue("superagent.target.ticket.id"))
			}
			for key, value := range want {
				got, _ := attrs.Value(key)
				assert.Equal(c, value, got.AsString(), string(key))
			}
		}
		assert.Equal(c, wanted, recorded)
	}, time.Second, time.Millisecond)
}
