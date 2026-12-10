package core

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

const coreResourcePrefix = APIPrefix + "/"

func isTrustedResourceRead(path string) bool {
	if path == watchdogReadPath || path == telemetryPerformancePath || strings.HasPrefix(path, telemetryTracePath+"/") {
		return true
	}
	rest, ok := strings.CutPrefix(path, coreResourcePrefix)
	if !ok {
		return false
	}
	collection, suffix, _ := strings.Cut(rest, "/")
	switch collection {
	case "issues", "tickets":
		_, subresource, _ := strings.Cut(suffix, "/")
		return !strings.HasPrefix(subresource, "meta/")
	case "trigger-messages", "outbox-messages", "threads", "internal-events":
		return true
	case "reports":
		// The router returns 404 for retired Report URLs, including on trusted read hosts.
		return true
	case "session-bindings":
		_, view, _ := strings.Cut(suffix, "/")
		return view == "" || view == "history" || view == "live" || view == "chat/history" || view == "chat/live"
	}
	return false
}

type coreListInput struct {
	Limit              string `query:"limit" hidden:"true"`
	Cursor             string `query:"cursor" doc:"Opaque cursor returned by the preceding page"`
	Order              string `query:"order" doc:"Use newest to read in reverse chronological order"`
	Preview            string `query:"preview" hidden:"true"`
	Trace              string `query:"trace" hidden:"true"`
	ThreadID           string `query:"threadId" hidden:"true"`
	IssueID            string `query:"issueId" hidden:"true"`
	TicketID           string `query:"ticketId" hidden:"true"`
	MessageID          string `query:"messageId" hidden:"true"`
	View               string `query:"view" hidden:"true"`
	Search             string `query:"search" hidden:"true"`
	Role               string `query:"role" hidden:"true"`
	UpdatedSince       string `query:"updatedSince" hidden:"true"`
	IssueCreatedAtFrom string `query:"issueCreatedAtFrom" hidden:"true"`
}

type threadReadInput struct {
	ID string `path:"threadId" doc:"Full Thread ID, encoded once as one path segment"`
}

type issueReadInput struct {
	ID string `path:"issueId"`
}

type ticketReadInput struct {
	Trace            string `query:"trace" hidden:"true"`
	View             string `query:"view" doc:"Use summary or sync for bounded current Ticket facts"`
	IncludeSummaries bool   `query:"includeSummaries" doc:"Include bounded goal, blocker and current Report summaries in the sync view"`
	ID               string `path:"ticketId"`
}

type reportReadInput struct {
	TicketID string `path:"ticketId"`
	Trace    string `query:"trace" hidden:"true"`
	ID       string `path:"reportId"`
}

type internalEventReadInput struct {
	Trace string `query:"trace" hidden:"true"`
	ID    string `path:"eventId"`
}

type bindingReadInput struct {
	Trace string `query:"trace" hidden:"true"`
	View  string `query:"view" hidden:"true"`
	ID    string `path:"bindingId"`
}

type issueActivityInput struct {
	ID      string `path:"issueId"`
	View    string `query:"view" doc:"Use conversation to read conversation events"`
	Filter  string `query:"filter" doc:"Activity filters are all, message and ticket. Conversation filters are all, router_routed, thread_direct, ticket_created, ticket_session_dispatch and report."`
	EventID string `query:"eventId" doc:"Find one conversation event. Combine only with view=conversation and the default all filter."`
	Order   string `query:"order" doc:"Activity uses newest order"`
	Limit   string `query:"limit" hidden:"true"`
	Cursor  string `query:"cursor" doc:"Opaque cursor returned by the preceding page"`
}

type issueConversationSummary struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Status        string `json:"status"`
	CreatedAt     string `json:"createdAt"`
	LastMessageAt string `json:"lastMessageAt,omitempty"`
}

type coreReadResponse struct {
	Status      int
	ContentType string `header:"Content-Type" hidden:"true"`
	Body        []byte
}

type coreHeadResponse struct {
	Status      int
	ContentType string `header:"Content-Type" hidden:"true"`
}

func (s *Server) registerCoreReadResources(api *httpAPI) {
	thread := api.schema(reflect.TypeFor[threadReadProjection]())
	issue := api.schema(reflect.TypeFor[Issue]())
	issueList := *api.huma.OpenAPI().Components.Schemas.SchemaFromRef(issue.Ref)
	issueList.Properties = maps.Clone(issueList.Properties)
	delete(issueList.Properties, "pullRequests")
	ticket := api.projectionSchema(reflect.TypeFor[ticketReadProjection]())
	ticketPreview := *api.huma.OpenAPI().Components.Schemas.SchemaFromRef(ticket.Ref)
	ticketPreview.Properties = maps.Clone(ticketPreview.Properties)
	delete(ticketPreview.Properties, "reports")
	ticketPreview.Required = slices.DeleteFunc(slices.Clone(ticketPreview.Required), func(field string) bool { return field == "goal" })
	report := api.projectionSchema(reflect.TypeFor[reportReadProjection]())
	event := api.projectionSchema(reflect.TypeFor[internalEventReadProjection]())
	binding := api.projectionSchema(reflect.TypeFor[bindingReadProjection]())
	sessionEntry := api.schema(reflect.TypeFor[sessionWorkspaceEntry]())
	issueSummary := api.schema(reflect.TypeFor[issueConversationSummary]())

	s.registerCoreList(api, "threads", "Threads", pageSchema(thread), nil)
	s.registerCoreList(api, "issues", "Issues", &huma.Schema{AnyOf: []*huma.Schema{changePageSchema(&issueList), pageSchema(issueSummary)}}, []*huma.Param{
		queryString("view", "Use conversation for activity-ordered Issue summaries"),
		queryString("search", "Case-insensitive Issue title or ID search for the conversation view"),
		queryString("updatedSince", "Read Issues changed after this RFC 3339 time"),
	})
	s.registerCoreList(api, "tickets", "Tickets", changePageSchema(&ticketPreview), []*huma.Param{
		queryString("issueId", "Filter Tickets by Issue"), queryString("messageId", "Filter Tickets by a material referencing this Trigger Message"),
		queryString("updatedSince", "Read Tickets changed after this RFC 3339 time"),
		queryString("issueCreatedAtFrom", "Include Tickets whose parent Issue was created at or after this RFC 3339 time"),
	})
	s.registerCoreList(api, "internal-events", "InternalEvents", pageSchema(event), []*huma.Param{
		queryString("ticketId", "Filter Internal Events referencing this Ticket"),
		queryString("messageId", "Filter routing events referencing this Trigger Message, including Issue titles in previews"),
	})
	s.registerCoreList(api, "session-bindings", "SessionBindings", &huma.Schema{AnyOf: []*huma.Schema{pageSchema(binding), pageSchema(sessionEntry)}}, []*huma.Param{
		queryString("ticketId", "Filter Session Bindings owned by a Ticket in the default view"),
		queryString("view", "Use workspace for activity-ordered Session summaries"),
		queryString("role", "Filter the workspace view by router, issue, or ticket"),
		queryString("search", "Search Session or owner names and IDs in the workspace view"),
	})

	registerCoreRecord(s, api, "threads/{threadId}", "Thread", thread, func(in *threadReadInput) (string, string) { return in.ID, "" })
	registerCoreRecord(s, api, "issues/{issueId}", "Issue", issue, func(in *issueReadInput) (string, string) { return in.ID, "" })
	registerJSONRead(s, api, huma.Operation{
		Path: coreResourcePrefix + "tickets/{ticketId}", OperationID: "getTicket", Summary: "Read Ticket",
		Tags: []string{"Core"}, Parameters: []*huma.Param{traceQuery()},
		Responses: api.readResponses(&huma.Schema{AnyOf: []*huma.Schema{ticket, api.schema(reflect.TypeFor[TicketSummary]()), api.schema(reflect.TypeFor[ticketSyncProjection]())}}, true),
	}, func(ctx context.Context, in *ticketReadInput, head bool) (json.RawMessage, error) {
		switch in.View {
		case "":
			return s.coreRecord(ctx, "tickets", in.ID, in.Trace == "true", !head)
		case "summary":
			return s.store.ticketSummary(ctx, in.ID)
		case "sync":
			return s.store.ticketSync(ctx, in.ID, in.IncludeSummaries)
		default:
			return nil, problem("invalid_argument", "unknown Ticket view")
		}
	})
	registerJSONRead(s, api, huma.Operation{
		Path: coreResourcePrefix + "tickets/{ticketId}/reports/{reportId}", OperationID: "getReport", Summary: "Read Ticket Report",
		Tags: []string{"Core"}, Parameters: []*huma.Param{traceQuery()}, Responses: api.readResponses(report, true),
	}, func(ctx context.Context, in *reportReadInput, _ bool) (json.RawMessage, error) {
		return s.store.getTicketReport(ctx, in.TicketID, in.ID, nil, in.Trace == "true")
	})
	registerCoreRecord(s, api, "internal-events/{eventId}", "InternalEvent", event, func(in *internalEventReadInput) (string, string) { return in.ID, in.Trace })
	registerJSONRead(s, api, huma.Operation{
		Path: sessionBindingPath, OperationID: "getSessionBinding", Summary: "Read SessionBinding",
		Tags: []string{"Core"}, Parameters: []*huma.Param{traceQuery(), queryString("view", "Use workspace for Session ownership and activity")},
		Responses: api.readResponses(&huma.Schema{AnyOf: []*huma.Schema{binding, sessionEntry}}, true),
	}, func(ctx context.Context, in *bindingReadInput, head bool) (json.RawMessage, error) {
		switch in.View {
		case "":
			return s.coreRecord(ctx, "session-bindings", in.ID, in.Trace == "true", !head)
		case "workspace":
			return s.store.getSessionWorkspaceEntry(ctx, in.ID)
		default:
			return nil, problem("invalid_argument", "unknown Session Binding view")
		}
	})

	activityResponse := pageSchema(api.projectionSchema(reflect.TypeFor[issueActivityProjection]()))
	registerJSONRead(s, api, huma.Operation{
		Path: coreResourcePrefix + "issues/{issueId}/activity", OperationID: "listIssueActivity",
		Summary: "List Issue activity", Tags: []string{"Core"}, Parameters: []*huma.Param{pageLimit(20)},
		Responses: api.readResponses(activityResponse, true),
	}, func(ctx context.Context, in *issueActivityInput, _ bool) (Page, error) {
		q := url.Values{
			"issueId": {in.ID}, "filter": {in.Filter}, "order": {in.Order}, "eventId": {in.EventID}, "limit": {in.Limit}, "cursor": {in.Cursor},
		}
		switch in.View {
		case "":
			if in.EventID != "" {
				return Page{}, problem("invalid_argument", "eventId requires the Issue conversation view")
			}
			return s.store.issueActivity(ctx, q)
		case "conversation":
			return s.store.issueConversation(ctx, q)
		default:
			return Page{}, problem("invalid_argument", "unknown Issue activity view")
		}
	})
	s.registerSessionBindingOperations(api)
}

func (s *Server) registerCoreList(api *httpAPI, kind, name string, schema *huma.Schema, filters []*huma.Param) {
	limitParam := pageLimit(50)
	if kind == "issues" {
		limitParam.Description += ". Defaults to 50 for Issues and 20 for the conversation view."
		limitParam.Schema.Default = nil
	}
	params := append([]*huma.Param{limitParam}, filters...)
	switch kind {
	case "tickets", "session-bindings", "internal-events":
		params = append(params, queryBoolean("preview", "Return the resource preview projection"), traceQuery())
	}
	registerJSONRead(s, api, huma.Operation{
		Path: coreResourcePrefix + kind, OperationID: "list" + name, Summary: "List " + kind,
		Tags: []string{"Core"}, Parameters: params, Responses: api.readResponses(schema, false),
	}, func(ctx context.Context, in *coreListInput, _ bool) (Page, error) {
		if kind == "issues" && in.View != "" {
			if in.View != "conversation" || in.UpdatedSince != "" || in.IssueCreatedAtFrom != "" {
				return Page{}, problem("invalid_argument", "unknown Issue list view")
			}
			return s.store.issueConversation(ctx, url.Values{"search": {in.Search}, "limit": {in.Limit}, "cursor": {in.Cursor}})
		}
		limit, err := coreListLimit(in.Limit, 50)
		if err != nil {
			return Page{}, err
		}
		if kind == "session-bindings" && in.View != "" {
			if in.View != "workspace" || in.TicketID != "" || in.IssueID != "" || in.ThreadID != "" || in.MessageID != "" ||
				in.UpdatedSince != "" || in.IssueCreatedAtFrom != "" || (in.Order != "" && in.Order != "newest") {
				return Page{}, problem("invalid_argument", "invalid Session workspace view or filters")
			}
			return s.store.listSessionWorkspace(ctx, limit, in.Role, in.Search, in.Cursor)
		}
		return s.store.listScoped(ctx, QueryRequest{
			Collection: kind, ThreadID: in.ThreadID, IssueID: in.IssueID, TicketID: in.TicketID, MessageID: in.MessageID,
			updatedSince: in.UpdatedSince, issueCreatedAtFrom: in.IssueCreatedAtFrom,
			Cursor: in.Cursor, Limit: limit, preview: in.Preview == "true", newest: in.Order == "newest", observerTrace: in.Trace == "true",
		}, nil, nil)
	})
}

func registerCoreRecord[I any](s *Server, api *httpAPI, resourcePath, name string, schema *huma.Schema, fields func(*I) (id, trace string)) {
	kind, _, _ := strings.Cut(resourcePath, "/")
	op := huma.Operation{
		Path: coreResourcePrefix + resourcePath, OperationID: "get" + name, Summary: "Read " + name,
		Tags: []string{"Core"}, Responses: api.readResponses(schema, true),
	}
	if kind != "threads" && kind != "issues" {
		op.Parameters = []*huma.Param{traceQuery()}
	}
	registerJSONRead(s, api, op, func(ctx context.Context, in *I, head bool) (json.RawMessage, error) {
		id, trace := fields(in)
		return s.coreRecord(ctx, kind, id, trace == "true", !head)
	})
}

func registerJSONRead[I, T any](s *Server, api *httpAPI, op huma.Operation, read func(context.Context, *I, bool) (T, error)) {
	op.Method = http.MethodGet
	op.SkipValidateParams = true // Existing readers validate input and return Core errors.
	head := headOperation(op)
	huma.Register(api.huma, op, func(ctx context.Context, input *I) (*coreReadResponse, error) {
		value, err := read(ctx, input, false)
		return s.encodeResourceResponse(ctx, value, err), nil
	})
	huma.Register(api.huma, head, func(ctx context.Context, input *I) (*coreHeadResponse, error) {
		value, err := read(ctx, input, true)
		response := s.encodeResourceResponse(ctx, value, err)
		return &coreHeadResponse{Status: response.Status, ContentType: response.ContentType}, nil
	})
}

func (s *Server) encodeResourceResponse(ctx context.Context, value any, err error) *coreReadResponse {
	status := http.StatusOK
	if err != nil {
		status, value = coreFailure(err)
	}
	// Preserve the SQL JSON projection and the shared credential scrubber.
	body, err := s.responseJSON(ctx, value)
	if err != nil {
		return &coreReadResponse{Status: http.StatusServiceUnavailable, ContentType: "text/plain; charset=utf-8", Body: []byte("response encoding failed\n")}
	}
	return &coreReadResponse{Status: status, ContentType: "application/json", Body: []byte(body + "\n")}
}

func (s *Server) observeResourceHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.store == nil || s.store.telemetry == nil || !s.store.telemetry.enabled {
			next.ServeHTTP(w, r)
			return
		}
		observed, request := s.store.telemetry.startHTTP(w, r)
		defer observed.finishRequest()
		next.ServeHTTP(observed, request)
	})
}

func (api *httpAPI) readResponses(schema *huma.Schema, detail bool) map[string]*huma.Response {
	responses := map[string]*huma.Response{
		"200": jsonResponse("Resource query succeeded", schema),
		"400": api.coreError("Invalid query, filter, path parameter or cursor"),
		"403": api.coreError("Request is outside the trusted Host or Origin boundary"),
		"503": api.coreError("Resource query unavailable"),
	}
	if detail {
		responses["404"] = api.coreError("Resource not found")
	}
	return responses
}

func headOperation(op huma.Operation) huma.Operation {
	op.Method = http.MethodHead
	op.OperationID += "Head"
	op.Parameters = slices.Clone(op.Parameters)
	responses := make(map[string]*huma.Response, len(op.Responses))
	for status, response := range op.Responses {
		responses[status] = &huma.Response{Description: response.Description, Headers: response.Headers}
	}
	op.Responses = responses
	return op
}

func queryString(name, description string) *huma.Param {
	return &huma.Param{Name: name, In: "query", Description: description, Schema: &huma.Schema{Type: huma.TypeString}}
}

func queryBoolean(name, description string) *huma.Param {
	return &huma.Param{Name: name, In: "query", Description: description, Schema: &huma.Schema{Type: huma.TypeBoolean}}
}

func traceQuery() *huma.Param {
	return queryBoolean("trace", "Include recorded Trace associations")
}

func pageLimit(defaultLimit int) *huma.Param {
	minLimit, maxLimit := 1.0, 200.0
	return &huma.Param{Name: "limit", In: "query", Description: "Maximum records per page", Schema: &huma.Schema{
		Type: huma.TypeInteger, Minimum: &minLimit, Maximum: &maxLimit, Default: defaultLimit,
	}}
}

func coreListLimit(raw string, fallback int) (int, error) {
	if raw == "" {
		return fallback, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, problem("invalid_argument", "limit must be an integer")
	}
	return limit, nil
}

func pageSchema(item *huma.Schema) *huma.Schema {
	return &huma.Schema{Type: huma.TypeObject, Required: []string{"items"}, Properties: map[string]*huma.Schema{
		"items": {Type: huma.TypeArray, Items: item}, "nextCursor": {Type: huma.TypeString},
	}}
}

func changePageSchema(item *huma.Schema) *huma.Schema {
	schema := pageSchema(item)
	schema.Properties["updatedThrough"] = &huma.Schema{Type: huma.TypeString, Description: "Change-mode high-water timestamp for the next round"}
	return schema
}
