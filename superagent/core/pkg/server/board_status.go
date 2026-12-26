package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"mime"
	"net/http"
	"reflect"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type boardStatusRequest struct {
	TargetStatus     string `json:"targetStatus" enum:"active,blocked,completed,canceled"`
	ExpectedRevision int    `json:"expectedRevision" minimum:"1"`
	OperationID      string `json:"operationId" minLength:"1" maxLength:"128"`
	Confirmation     string `json:"confirmation,omitempty" minLength:"32" maxLength:"32" doc:"Required only for Issue terminal changes. Use the snapshot from the preview."`
}

type ticketBoardStatusRequest struct {
	TargetStatus     string `json:"targetStatus" enum:"active,blocked,completed,canceled"`
	ExpectedRevision int    `json:"expectedRevision" minimum:"1"`
	OperationID      string `json:"operationId" minLength:"1" maxLength:"128"`
}

type boardStatusResult struct {
	ID               string                `json:"id"`
	Status           string                `json:"status" enum:"active,blocked,completed,canceled"`
	Revision         int                   `json:"revision"`
	EventID          string                `json:"eventId"`
	SessionBindingID string                `json:"sessionBindingId,omitempty" doc:"Binding whose stop/archive progress can be read from the Session Bindings API."`
	AffectedTickets  []boardAffectedTicket `json:"affectedTickets,omitempty" doc:"Tickets changed by an Issue terminal decision and their cleanup bindings."`
}

type boardStatusDecision struct {
	Version        int                `json:"version"`
	Source         string             `json:"source"`
	Cause          string             `json:"cause"`
	ObjectKind     string             `json:"objectKind"`
	ObjectID       string             `json:"objectId"`
	IssueID        string             `json:"issueId"`
	From           string             `json:"from"`
	To             string             `json:"to"`
	BeforeRevision int                `json:"beforeRevision"`
	AfterRevision  int                `json:"afterRevision"`
	RootEventID    string             `json:"rootEventId"`
	Digest         string             `json:"digest,omitempty"`
	Result         *boardStatusResult `json:"result,omitempty"`
}

func (s *Server) registerBoardStatus(api *httpAPI) {
	s.registerBoardIssuePreview(api)
	for _, role := range []string{"issue", "ticket"} {
		targets := "Targets: active, blocked, completed or canceled. Terminal changes queue Session cleanup when needed."
		var requestSchema *huma.Schema
		if role == "issue" {
			targets = "Terminal Issue changes require the confirmation snapshot from the preview, even when no Tickets are affected. An outdated snapshot returns 409. The Issue queues only a stop; changed Tickets queue stop and archive."
			requestSchema = api.schema(reflect.TypeFor[boardStatusRequest]())
		} else {
			requestSchema = api.schema(reflect.TypeFor[ticketBoardStatusRequest]())
		}
		api.registerRaw(huma.Operation{
			Method: http.MethodPost, Path: coreResourcePrefix + role + "s/{id}/status",
			OperationID: map[string]string{"issue": "changeIssueBoardStatus", "ticket": "changeTicketBoardStatus"}[role],
			Tags:        []string{"Core"},
			Summary:     "Change " + role + " status from the board",
			Description: "Direct Core Host and same-origin requests only. No credential, reason or evidence. A matching operationId returns the original committed result. " + targets,
			Parameters:  []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: huma.TypeString, MinLength: new(1), MaxLength: new(512)}}},
			RequestBody: &huma.RequestBody{Required: true, Content: jsonContent(requestSchema)},
			Responses: map[string]*huma.Response{
				"200": jsonResponse("Committed status change", api.schema(reflect.TypeFor[boardStatusResult]())),
				"400": api.coreError("Invalid request"),
				"403": api.coreError("Request is outside the trusted Host or Origin boundary"),
				"404": api.coreError("Work item not found"),
				"409": api.coreError("Revision, transition, pending work or Session cleanup conflict"),
				"503": api.coreError("Core unavailable or result unconfirmed"),
			},
		}, s.observeResourceHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.changeBoardStatus(w, r, role)
		})).ServeHTTP)
	}
}

func (s *Server) changeBoardStatus(w http.ResponseWriter, r *http.Request, role string) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		s.fail(w, model.Problem("invalid_argument", "Content-Type must be application/json"))
		return
	}
	body, err := readRequestBody(w, r, 16<<10)
	if err != nil {
		s.fail(w, err)
		return
	}
	var request boardStatusRequest
	if role == "ticket" {
		var ticketRequest ticketBoardStatusRequest
		err = decodeStrict(body, &ticketRequest)
		request = boardStatusRequest{TargetStatus: ticketRequest.TargetStatus, ExpectedRevision: ticketRequest.ExpectedRevision, OperationID: ticketRequest.OperationID}
	} else {
		err = decodeStrict(body, &request)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	result, err := s.store.commitBoardStatus(r.Context(), role, chi.URLParam(r, "id"), request)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.write(w, http.StatusOK, result)
}

func (s *Store) commitBoardStatus(ctx context.Context, role, id string, request boardStatusRequest) (json.RawMessage, error) {
	finish := terminal(request.TargetStatus)
	issueFinish := role == "issue" && finish
	if id == "" || len(id) > 512 || request.ExpectedRevision < 1 || len(request.OperationID) > 128 ||
		strings.TrimSpace(request.OperationID) == "" || strings.ContainsRune(request.OperationID, 0) ||
		(request.TargetStatus != "active" && request.TargetStatus != "blocked" && !finish) {
		return nil, model.Problem("invalid_argument", "expected a work item ID, supported targetStatus, expectedRevision and operationId")
	}
	if issueFinish && len(request.Confirmation) != 32 || !issueFinish && request.Confirmation != "" {
		return nil, model.Problem("invalid_argument", "only terminal Issue changes require a confirmation snapshot")
	}
	eventID := model.CreationKey("evt", "board-status", request.OperationID)
	digest := model.CreationDigest(struct {
		Role, ID string
		Request  boardStatusRequest
	}{role, id, request})
	return s.commitWorkMutation(ctx, sessionpkg.SessionBinding{}, "board_status", request.OperationID, false, func(ctx context.Context, tx *sql.Tx, _ sessionpkg.SessionBinding) (any, error) {
		var prior boardStatusDecision
		err := readJSON(ctx, tx, `SELECT coalesce(internal_info,'{}') FROM internal_events WHERE event_id=?`, &prior, eventID)
		if err == nil {
			var correctRoute bool
			if err := tx.QueryRowContext(ctx, `SELECT sender_kind='core' AND sender_id='core'
 AND receiver_kind=? AND receiver_id=? AND NOT requires_delivery AND delivery_status IS NULL
 FROM internal_events WHERE event_id=?`, role, id, eventID).Scan(&correctRoute); err != nil {
				return nil, storageError()
			}
			if correctRoute && prior.Version == 1 && prior.Source == "board" && prior.Cause == "direct" &&
				prior.Digest == digest && prior.ObjectKind == role && prior.ObjectID == id && prior.RootEventID == eventID &&
				prior.Result != nil && prior.Result.ID == id && prior.Result.Status == request.TargetStatus &&
				prior.Result.Revision == request.ExpectedRevision+1 && prior.Result.EventID == eventID {
				return prior.Result, nil
			}
			return nil, model.Problem("conflict", "operationId already used for another board change")
		}
		if errorCode(err) != "not_found" {
			return nil, err
		}

		var from, issueID, bindingID string
		var result boardStatusResult
		var revision int
		var save func() error
		recipient := delivery.Identity{Kind: role}
		switch role {
		case "issue":
			issue, err := issuepkg.Read(ctx, tx, id)
			if err != nil {
				return nil, err
			}
			from, issueID, bindingID, revision = issue.Status, id, issue.SessionBindingID, issue.Revision
			recipient.IssueID = id
			save = func() error {
				if issueFinish {
					if err := s.finishBoardIssue(ctx, tx, issue, request, eventID, &result); err != nil {
						return err
					}
				}
				issue.Status, issue.StatusContent, issue.Revision = request.TargetStatus, nil, revision+1
				return issuepkg.Save(ctx, tx, &issue)
			}
		case "ticket":
			ticket, err := ticketpkg.Read(ctx, tx, id)
			if err != nil {
				return nil, err
			}
			issue, err := issuepkg.Read(ctx, tx, ticket.IssueID)
			if err != nil {
				return nil, err
			}
			ticket, err = ticketpkg.ReadInIssue(ctx, tx, issue.ID, id)
			if err != nil {
				return nil, err
			}
			if !issueRunnable(issue) {
				return nil, model.Problem("conflict", "reopen the parent Issue before changing this Ticket")
			}
			from, issueID, bindingID, revision = ticket.Status, issue.ID, ticket.CurrentSessionBindingID, ticket.Revision
			recipient.TicketID = id
			save = func() error {
				if finish {
					var err error
					result.SessionBindingID, err = s.finishBoardTicket(ctx, tx, &ticket, request.TargetStatus, eventID)
					return err
				}
				if terminal(from) && bindingID == "" {
					if _, err := s.restoreUnassignedTicketBinding(ctx, tx, ticket); err != nil {
						return err
					}
				}
				ticket.Status, ticket.StatusContent, ticket.Revision = request.TargetStatus, nil, revision+1
				return ticketpkg.Save(ctx, tx, &ticket)
			}
		default:
			return nil, model.Problem("invalid_argument", "unknown board work item kind")
		}
		if err := checkRevision(id, request.ExpectedRevision, revision); err != nil {
			return nil, err
		}
		kind := boardStatusEventKind(role, from, request.TargetStatus)
		if kind == "" {
			return nil, model.Problem("conflict", "that board status transition is not available")
		}
		if !finish || issueFinish {
			if err := checkBoardStatusSafety(ctx, tx, role, id, issueID, bindingID, from, request.TargetStatus); err != nil {
				return nil, err
			}
		}
		if err := save(); err != nil {
			return nil, err
		}
		result.ID, result.Status, result.Revision, result.EventID = id, request.TargetStatus, revision+1, eventID
		if err := recordBoardStatus(ctx, tx, eventID, recipient, kind, boardStatusDecision{
			Version: 1, Source: "board", Cause: "direct", ObjectKind: role, ObjectID: id, IssueID: issueID,
			From: from, To: request.TargetStatus, BeforeRevision: revision, AfterRevision: revision + 1,
			RootEventID: eventID, Digest: digest,
			Result: &result,
		}); err != nil {
			return nil, err
		}
		if err := recordBoardCascade(ctx, tx, id, request.TargetStatus, eventID, result.AffectedTickets); err != nil {
			return nil, err
		}
		return result, nil
	}, nil)
}

func boardStatusEventKind(role, from, to string) string {
	if from == to {
		return ""
	}
	if terminal(from) && to == "active" {
		return role + "_reopened"
	}
	if from != "active" && from != "blocked" && (role != "ticket" || from != "pending") {
		return ""
	}
	if to == "blocked" {
		return role + "_blocked"
	}
	if terminal(to) {
		return role + "_" + to
	}
	if to != "active" {
		return ""
	}
	if role == "issue" {
		return "issue_unblocked"
	}
	return "ticket_activated"
}

func recordBoardStatus(ctx context.Context, tx *sql.Tx, eventID string, recipient delivery.Identity, kind string, decision boardStatusDecision) error {
	info, err := json.Marshal(decision)
	if err != nil {
		return storageError()
	}
	labels := map[string]string{"pending": "待处理", "active": "进行中", "blocked": "已阻塞", "completed": "已完成", "canceled": "已取消"}
	event := delivery.Event{
		ID: eventID, Kind: kind, Sender: delivery.Identity{Kind: "core"}, Recipient: recipient, InternalInfo: info,
	}
	prefix := "看板直接操作："
	if decision.Cause == "issue_cascade" {
		prefix = "父 Issue " + decision.IssueID + " 在看板改为" + labels[decision.To] + "，级联："
		event.Refs = []delivery.Reference{{Kind: "internal_event", ID: decision.RootEventID}}
	}
	event.Content = ticketpkg.Markdown(prefix + labels[decision.From] + " → " + labels[decision.To])
	return delivery.EnqueueEvent(ctx, tx, event)
}

func checkBoardStatusSafety(ctx context.Context, tx *sql.Tx, role, id, issueID, bindingID, from, to string) error {
	var binding sessionpkg.SessionBinding
	if bindingID != "" {
		var err error
		binding, err = readBindingByID(ctx, tx, bindingID)
		if code := errorCode(err); code == "not_found" || code == "stale_binding" {
			return model.Problem("conflict", "current Session binding is missing or inconsistent")
		}
		if err != nil {
			return err
		}
		if binding.Role != role || binding.OwnerID != id || binding.RetiredAt != "" || binding.State == "revoked" ||
			(role == "ticket" && (binding.IssueID != issueID || binding.TicketID != id)) {
			return model.Problem("conflict", "current Session binding ownership is inconsistent")
		}
		if binding.Archive != nil || binding.ConfigChange != nil || binding.ReplacementStarted ||
			(binding.Recovery != nil && (binding.Recovery.Status == "reconciling" || binding.Recovery.Status == "observing")) ||
			!boardStopSettled(binding) {
			return model.Problem("conflict", "Session stop, archive, configuration change or recovery has not settled; retry after it settles")
		}
		if terminal(from) && binding.HandoffPending && binding.SessionUID == "" && binding.PreparationStarted {
			return model.Problem("conflict", "previous Session preparation has not settled; retry after it settles")
		}
	}
	if to != "active" || (role == "issue" && !terminal(from)) {
		return nil
	}
	var oldInput bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM internal_events
 WHERE receiver_kind=? AND receiver_id=? AND requires_delivery AND delivery_status IN ('pending','dispatching')
 AND seq>coalesce((SELECT seq FROM internal_events WHERE event_id=?),0))`,
		role, id, boardStopEventID(binding)).Scan(&oldInput); err != nil {
		return storageError()
	}
	if role == "ticket" && binding.SessionUID != "" && binding.LastError != "session_archived" &&
		(binding.State != "ready" || binding.ReminderEventID == "") && !oldInput {
		reply, err := awaitingDispatch(ctx, tx, binding)
		if err != nil {
			return storageError()
		}
		oldInput = reply != ""
	}
	if oldInput {
		return model.Problem("conflict", "activation would release prior Session input or a reply reminder; settle the prior work first")
	}
	return nil
}

func boardStopSettled(binding sessionpkg.SessionBinding) bool {
	stop := binding.Stop
	if stop == nil {
		return true
	}
	if stop.BoardEventID != "" {
		return stop.ObservationGap == stopQuiescent
	}
	if stop.Status == "requested" || stop.Status == "dispatching" {
		return false
	}
	return !binding.PreparationStarted && binding.SessionUID == "" ||
		binding.LastError == "session_archived" ||
		binding.Close != nil && binding.Close.ResourceVersion != "" ||
		stop.Observation != nil && stop.Observation.State == "idle" ||
		stop.ObservationGap == stopQuiescent ||
		stop.Status == "observed" && stop.Receipt != nil && stop.Receipt.Result == "noActiveWork"
}
