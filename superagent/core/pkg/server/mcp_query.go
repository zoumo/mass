package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func validIncludes(includes []string, allowed ...string) error {
	seen := map[string]bool{}
	for _, include := range includes {
		if seen[include] || !slices.Contains(allowed, include) {
			return model.Problem("invalid_argument", "include contains an unavailable or repeated expansion")
		}
		seen[include] = true
	}
	return nil
}

func (s *Server) mcpQuery(ctx context.Context, b sessionpkg.SessionBinding, tool string, raw []byte) (any, error) {
	switch tool {
	case "list_trigger_messages", "list_issues", "list_tickets":
		return s.mcpList(ctx, b, tool, raw)
	case "get_trigger_message":
		if b.Role == "ticket" {
			return s.store.ticket.QueryBound(ctx, ticketBindingFromCore(b), "get_trigger_message", raw)
		}
		var q struct {
			MessageID string   `json:"messageId"`
			Include   []string `json:"include,omitempty"`
		}
		if err := decodeStrict(raw, &q); err != nil {
			return nil, err
		}
		allowed := []string{"thread", "replies"}
		if b.Role == "router" {
			allowed = append(allowed, "routing")
		}
		if err := validIncludes(q.Include, allowed...); err != nil {
			return nil, err
		}
		value, err := s.store.mcpRecord(ctx, b, "messages", q.MessageID)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(q.Include, "routing") {
			delete(value, "routing")
			delete(value, "relations")
		}
		if slices.Contains(q.Include, "thread") {
			var thread string
			_ = json.Unmarshal(value["threadId"], &thread)
			value["thread"], err = s.store.getScoped(ctx, "threads", thread, &b, nil)
			if err != nil {
				return nil, err
			}
		}
		if slices.Contains(q.Include, "replies") {
			value["replies"], err = s.store.mcpExpansion(ctx, b, QueryRequest{Collection: "outbox", MessageID: q.MessageID})
			if err != nil {
				return nil, err
			}
		}
		return value, nil
	case "get_issue":
		if b.Role == "router" {
			var q struct {
				IssueID string `json:"issueId"`
			}
			if err := decodeStrict(raw, &q); err != nil {
				return nil, err
			}
			if q.IssueID == "" {
				return nil, model.Problem("invalid_argument", "issueId is required")
			}
			return s.store.mcpRecord(ctx, b, "issues", q.IssueID)
		}
		var q struct {
			Include []string `json:"include,omitempty"`
		}
		if err := decodeStrict(raw, &q); err != nil {
			return nil, err
		}
		if err := validIncludes(q.Include, "executionTemplates", "scheduledTasks", "pullRequests"); err != nil {
			return nil, err
		}
		value, err := s.store.mcpRecord(ctx, b, "issues", b.OwnerID)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(q.Include, "pullRequests") {
			delete(value, "pullRequests")
		}
		if slices.Contains(q.Include, "executionTemplates") {
			value["executionTemplates"], err = json.Marshal(s.config.Sessions.Ticket.templateSummaries())
			if err != nil {
				return nil, err
			}
		}
		if slices.Contains(q.Include, "scheduledTasks") {
			value["scheduledTasks"], err = s.store.mcpExpansion(ctx, b, QueryRequest{Collection: "scheduled-tasks"})
			if err != nil {
				return nil, err
			}
		}
		return value, nil
	case "get_ticket":
		if b.Role == "ticket" {
			return s.store.ticket.QueryBound(ctx, ticketBindingFromCore(b), tool, raw)
		}
		var q struct {
			TicketID string `json:"ticketId"`
		}
		if err := decodeStrict(raw, &q); err != nil {
			return nil, err
		}
		value, err := s.store.mcpRecord(ctx, b, "tickets", q.TicketID)
		if err == nil {
			markMCPTicketTarget(ctx, q.TicketID)
		}
		return value, err
	case "get_scheduled_task":
		var q struct {
			ScheduledTaskID string `json:"scheduledTaskId"`
		}
		if err := decodeStrict(raw, &q); err != nil {
			return nil, err
		}
		return s.store.mcpRecord(ctx, b, "scheduled-tasks", q.ScheduledTaskID)
	}
	return nil, model.Problem("forbidden", "unknown scoped query")
}

func (s *Store) mcpRecord(ctx context.Context, b sessionpkg.SessionBinding, collection, id string) (map[string]json.RawMessage, error) {
	if strings.TrimSpace(id) == "" {
		return nil, model.Problem("invalid_argument", "record ID is required")
	}
	raw, err := s.getScoped(ctx, collection, id, &b, nil)
	if err != nil {
		return nil, err
	}
	var value map[string]json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, storageError()
	}
	return value, nil
}

func (s *Store) mcpExpansion(ctx context.Context, b sessionpkg.SessionBinding, q QueryRequest) (json.RawMessage, error) {
	var items []json.RawMessage
	q.Limit = 200
	for {
		page, err := s.listScoped(ctx, q, &b, nil)
		if err != nil {
			return nil, err
		}
		items = append(items, page.Items...)
		if page.NextCursor == "" {
			break
		}
		q.Cursor = page.NextCursor
	}
	if items == nil {
		return json.RawMessage(`[]`), nil
	}
	return json.Marshal(items)
}

func (s *Server) mcpList(ctx context.Context, b sessionpkg.SessionBinding, tool string, raw []byte) (any, error) {
	var q QueryRequest
	switch tool {
	case "list_trigger_messages":
		var r struct {
			ThreadID string `json:"threadId,omitempty"`
			Cursor   string `json:"cursor,omitempty"`
			Limit    *int   `json:"limit,omitempty"`
		}
		if err := decodeStrict(raw, &r); err != nil {
			return nil, err
		}
		q = QueryRequest{Collection: "messages", ThreadID: r.ThreadID, Cursor: r.Cursor, Limit: 50}
		if r.Limit != nil {
			q.Limit = *r.Limit
		}
	case "list_issues":
		var r struct {
			Query  string `json:"query,omitempty"`
			Cursor string `json:"cursor,omitempty"`
			Limit  *int   `json:"limit,omitempty"`
		}
		if err := decodeStrict(raw, &r); err != nil {
			return nil, err
		}
		q = QueryRequest{Collection: "issues", search: r.Query, Cursor: r.Cursor, Limit: 50}
		if r.Limit != nil {
			q.Limit = *r.Limit
		}
	case "list_tickets":
		var r struct {
			Status string `json:"status,omitempty"`
			Cursor string `json:"cursor,omitempty"`
			Limit  *int   `json:"limit,omitempty"`
		}
		if err := decodeStrict(raw, &r); err != nil {
			return nil, err
		}
		if r.Status != "" && !slices.Contains([]string{"pending", "active", "blocked", "completed", "canceled"}, r.Status) {
			return nil, model.Problem("invalid_argument", "invalid Ticket status")
		}
		q = QueryRequest{Collection: "tickets", status: r.Status, Cursor: r.Cursor, Limit: 50}
		if r.Limit != nil {
			q.Limit = *r.Limit
		}
	}
	page, err := s.store.listScoped(ctx, q, &b, nil)
	if err != nil {
		return nil, err
	}
	return page, nil
}
