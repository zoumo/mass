package server

import (
	"context"
	"database/sql"
	"net/http"
	"reflect"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type boardTicketVersion struct {
	ID       string `json:"id"`
	Status   string `json:"status" enum:"pending,active,blocked"`
	Revision int    `json:"revision"`
}

type boardIssuePreview struct {
	ID           string               `json:"id"`
	Revision     int                  `json:"revision"`
	TargetStatus string               `json:"targetStatus" enum:"completed,canceled"`
	Tickets      []boardTicketVersion `json:"tickets" doc:"All nonterminal Tickets, without pagination."`
	Confirmation string               `json:"confirmation" doc:"Opaque snapshot of the Issue revision, target status and all Ticket versions."`
}

type boardAffectedTicket struct {
	ID               string `json:"id"`
	Revision         int    `json:"revision"`
	EventID          string `json:"eventId"`
	SessionBindingID string `json:"sessionBindingId,omitempty"`
	before           boardTicketVersion
}

func (s *Server) registerBoardIssuePreview(api *httpAPI) {
	api.registerRaw(huma.Operation{
		Method: http.MethodGet, Path: coreResourcePrefix + "issues/{id}/status-preview",
		OperationID: "previewIssueBoardStatus", Tags: []string{"Core"},
		Summary: "Preview a terminal Issue status change and all affected Tickets",
		Parameters: []*huma.Param{
			{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: huma.TypeString, MinLength: new(1), MaxLength: new(512)}},
			{Name: "targetStatus", In: "query", Required: true, Schema: &huma.Schema{Type: huma.TypeString, Enum: []any{"completed", "canceled"}}},
		},
		Responses: map[string]*huma.Response{
			"200": jsonResponse("Issue and Ticket confirmation snapshot", api.schema(reflect.TypeFor[boardIssuePreview]())),
			"400": api.coreError("Invalid request"),
			"404": api.coreError("Issue not found"),
			"409": api.coreError("Transition is not available"),
			"503": api.coreError("Core unavailable"),
		},
	}, s.observeResourceHTTP(http.HandlerFunc(s.previewBoardIssueStatus)).ServeHTTP)
}

func (s *Server) previewBoardIssueStatus(w http.ResponseWriter, r *http.Request) {
	id, target := chi.URLParam(r, "id"), r.URL.Query().Get("targetStatus")
	if id == "" || len(id) > 512 || !terminal(target) {
		s.fail(w, model.Problem("invalid_argument", "expected an Issue ID and terminal targetStatus"))
		return
	}
	preview, err := s.store.boardIssuePreview(r.Context(), id, target)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.write(w, http.StatusOK, preview)
}

func (s *Store) boardIssuePreview(ctx context.Context, id, target string) (boardIssuePreview, error) {
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return boardIssuePreview{}, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	issue, err := issuepkg.Read(ctx, tx, id)
	if err != nil {
		return boardIssuePreview{}, err
	}
	if boardStatusEventKind("issue", issue.Status, target) == "" {
		return boardIssuePreview{}, model.Problem("conflict", "that board status transition is not available")
	}
	preview, err := readBoardIssuePreview(ctx, tx, issue, target)
	if err != nil {
		return boardIssuePreview{}, err
	}
	if err := tx.Commit(); err != nil {
		return boardIssuePreview{}, storageError()
	}
	return preview, nil
}

func readBoardIssuePreview(ctx context.Context, tx *sql.Tx, issue issuepkg.Issue, target string) (boardIssuePreview, error) {
	preview := boardIssuePreview{ID: issue.ID, Revision: issue.Revision, TargetStatus: target, Tickets: []boardTicketVersion{}}
	rows, err := tx.QueryContext(ctx, "SELECT id,body->>'$.status',body->>'$.revision' "+unfinishedTicketsInIssue+" ORDER BY seq", issue.ID)
	if err != nil {
		return preview, storageError()
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var version boardTicketVersion
		if err := rows.Scan(&version.ID, &version.Status, &version.Revision); err != nil {
			return preview, storageError()
		}
		preview.Tickets = append(preview.Tickets, version)
	}
	if err := rows.Err(); err != nil {
		return preview, storageError()
	}
	preview.Confirmation = model.CreationDigest(preview)
	return preview, nil
}

func (s *Store) finishBoardIssue(ctx context.Context, tx *sql.Tx, issue issuepkg.Issue, request boardStatusRequest, eventID string, result *boardStatusResult) error {
	preview, err := readBoardIssuePreview(ctx, tx, issue, request.TargetStatus)
	if err != nil {
		return err
	}
	if request.Confirmation != preview.Confirmation {
		return model.Problem("conflict", "affected Tickets changed; preview and confirm again")
	}
	result.SessionBindingID, err = stopBoardIssue(ctx, tx, issue.SessionBindingID, eventID)
	if err != nil {
		return err
	}
	for _, version := range preview.Tickets {
		ticket, err := ticketpkg.ReadInIssue(ctx, tx, issue.ID, version.ID)
		if err != nil {
			return err
		}
		childEventID := model.CreationKey("evt", "board-issue-cascade:"+eventID, ticket.ID)
		bindingID, err := s.finishBoardTicket(ctx, tx, &ticket, request.TargetStatus, childEventID)
		if err != nil {
			return err
		}
		result.AffectedTickets = append(result.AffectedTickets, boardAffectedTicket{
			ID: ticket.ID, Revision: ticket.Revision, EventID: childEventID, SessionBindingID: bindingID, before: version,
		})
	}
	return nil
}

func recordBoardCascade(ctx context.Context, tx *sql.Tx, issueID, status, rootEventID string, tickets []boardAffectedTicket) error {
	for _, ticket := range tickets {
		if err := recordBoardStatus(ctx, tx, ticket.EventID, delivery.Identity{Kind: "ticket", TicketID: ticket.ID}, "ticket_"+status, boardStatusDecision{
			Version: 1, Source: "board", Cause: "issue_cascade", ObjectKind: "ticket", ObjectID: ticket.ID, IssueID: issueID,
			From: ticket.before.Status, To: status, BeforeRevision: ticket.before.Revision, AfterRevision: ticket.Revision, RootEventID: rootEventID,
		}); err != nil {
			return err
		}
	}
	return nil
}
