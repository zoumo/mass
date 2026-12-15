package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/sessionbinding"
	entticket "github.com/zoumo/mass/superagent/pkg/core/internal/ent/ticket"
)

type Material struct {
	Label     string `json:"label,omitempty"`
	URI       string `json:"uri,omitempty"`
	MessageID string `json:"messageId,omitempty"`
}

type Completion struct {
	Reason           string   `json:"reason"`
	Evidence         []string `json:"evidence"`
	CompletedAt      string   `json:"completedAt"`
	SessionBindingID string   `json:"sessionBindingId"`
}

type Ticket struct {
	ID                        string           `json:"id"`
	IssueID                   string           `json:"issueId"`
	Title                     string           `json:"title"`
	Requirements              string           `json:"goal"`
	RequirementsRevision      int              `json:"goalRevision"`
	LatestRequirementsEventID string           `json:"latestRequirementsEventId,omitempty"`
	Blockers                  []Blocker        `json:"blockers,omitempty"`
	ResolvedBlockers          []Blocker        `json:"resolvedBlockers,omitempty"`
	Reports                   []Report         `json:"reports,omitempty"`
	Workspace                 string           `json:"workspace"`
	Template                  string           `json:"template"`
	ExecutionProfile          ExecutionProfile `json:"executionProfile"`
	Materials                 []Material       `json:"materials,omitempty"`
	Status                    string           `json:"status"`
	Revision                  int              `json:"revision"`
	CurrentSessionBindingID   string           `json:"currentSessionBindingId,omitempty"`
	CreatedAt                 string           `json:"createdAt"`
	UpdatedAt                 string           `json:"updatedAt"`
	Completion                *Completion      `json:"completion,omitempty"`
	Cancellation              *LifecycleChange `json:"cancellation,omitempty"`
	Reopening                 *LifecycleChange `json:"reopening,omitempty"`
	promptEventKind           string           // Set only on the copy used for dispatch.
}

func (i Ticket) MarshalAgentPromptJSON() ([]byte, error) {
	view := map[string]any{"id": i.ID, "status": i.Status}
	switch i.promptEventKind {
	case routedMessageKind:
		view["revision"] = i.Revision
	case reportSubmittedKind:
		view["title"] = i.Title
	}
	if i.promptEventKind != routedMessageKind {
		view["revision"] = i.Revision
		view["goal"], view["goalRevision"] = i.Requirements, i.RequirementsRevision
	}
	if i.promptEventKind != reportSubmittedKind && len(i.Blockers) != 0 {
		view["blockers"] = i.Blockers
	}
	if i.promptEventKind != routedMessageKind && i.promptEventKind != reportSubmittedKind && len(i.Materials) != 0 {
		view["materials"] = i.Materials
	}
	return json.Marshal(view)
}

type CreateTicketRequest struct {
	OperationID string     `json:"operationId"`
	Title       string     `json:"title"`
	Goal        string     `json:"goal,omitempty"`
	Workspace   string     `json:"workspace,omitempty"`
	Template    string     `json:"template"`
	Materials   []Material `json:"materials,omitempty"`
	Start       bool       `json:"start,omitempty"`
}

type StartTicketRequest struct {
	OperationID      string              `json:"operationId"`
	TicketID         string              `json:"ticketId"`
	ExpectedRevision int                 `json:"expectedRevision"`
	Resolve          []BlockerResolution `json:"resolve,omitempty"`
	Template         *string             `json:"template,omitempty"`
}

// UnmarshalJSON distinguishes omitted selections from explicit null values.
func (r *StartTicketRequest) UnmarshalJSON(data []byte) error {
	type request StartTicketRequest
	wire := struct {
		*request
		Template json.RawMessage `json:"template"`
	}{request: (*request)(r)}
	if err := decodeStrict(data, &wire); err != nil {
		return err
	}
	if len(wire.Template) == 0 {
		r.Template = nil
	} else if err := json.Unmarshal(wire.Template, &r.Template); err != nil || r.Template == nil {
		return problem("invalid_argument", "template must be a string")
	}
	return nil
}

type CompleteRequest struct {
	OperationID      string   `json:"operationId"`
	ExpectedRevision int      `json:"expectedRevision"`
	Reason           string   `json:"reason"`
	Evidence         []string `json:"evidence"`
}

type CompleteTicketRequest struct {
	CompleteRequest
	TicketID string `json:"ticketId"`
}

type WorkReceipt struct {
	Ticket              Ticket          `json:"ticket"`
	SessionBinding      *SessionBinding `json:"sessionBinding,omitempty"`
	NotificationEventID string          `json:"notificationEventId,omitempty"`
}

func (s *Store) workCommand(ctx context.Context, b SessionBinding, tool string, raw []byte) (json.RawMessage, error) {
	if b.Role != "issue" {
		return nil, problem("forbidden", "only Issue can manage its work")
	}
	switch tool {
	case "create_ticket":
		var r CreateTicketRequest
		if err := decodeStrict(raw, &r); err != nil {
			return nil, err
		}
		return s.commitWork(ctx, b, tool, r.OperationID, s.createTicket(r))
	case "start_ticket":
		var r StartTicketRequest
		if err := decodeStrict(raw, &r); err != nil {
			return nil, err
		}
		return s.commitWork(ctx, b, tool, r.OperationID, s.startTicket(r))
	case "ticket_update_requirements":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r UpdateRequirementsRequest) string { return r.OperationID }, updateRequirements)
	case "ticket_session_input":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r TicketSessionInputRequest) string { return r.OperationID }, ticketSessionInput)
	case "ticket_update_blockers":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r UpdateBlockersRequest) string { return r.OperationID }, updateBlockers)
	case "ticket_complete":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r CompleteTicketRequest) string { return r.OperationID }, completeTicket)
	case "issue_complete":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r CompleteRequest) string { return r.OperationID }, completeIssue)
	case "create_scheduled_task":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r CreateScheduledTaskRequest) string { return r.OperationID }, createScheduledTask)
	case "update_scheduled_task":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r UpdateScheduledTaskRequest) string { return r.OperationID }, updateScheduledTask)
	case "delete_scheduled_task":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r ScheduledTaskRevision) string { return r.OperationID }, deleteScheduledTask)
	case "ticket_cancel", "ticket_reopen":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r TicketLifecycleRequest) string { return r.OperationID },
			func(r TicketLifecycleRequest) workMutation { return changeTicketLifecycle(tool, r) })
	case "issue_cancel", "issue_reopen":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r LifecycleRequest) string { return r.OperationID },
			func(r LifecycleRequest) workMutation { return changeIssueLifecycle(tool, r) })
	default:
		return nil, problem("forbidden", "tool is outside current role capability")
	}
}

func decodeWorkCommand[T any](ctx context.Context, s *Store, b SessionBinding, kind string, raw []byte, operationID func(T) string, apply func(T) workMutation) (json.RawMessage, error) {
	var r T
	if err := decodeStrict(raw, &r); err != nil {
		return nil, err
	}
	return s.commitWork(ctx, b, kind, operationID(r), apply(r))
}

type workMutation func(context.Context, *sql.Tx, SessionBinding) (any, error)

func (s *Store) commitWork(ctx context.Context, b SessionBinding, kind, operationID string, apply workMutation) (json.RawMessage, error) {
	return s.commitWorkMutation(ctx, b, kind, operationID, kind != "submit_report", apply, nil)
}

func (s *Store) commitScheduledTaskOperator(ctx context.Context, kind, operationID string, apply workMutation) (json.RawMessage, error) {
	return s.commitWorkMutation(ctx, SessionBinding{Role: "operator"}, kind, operationID, false, apply, nil)
}

func (s *Store) commitWorkMutation(ctx context.Context, b SessionBinding, kind, operationID string, requireBinding bool, apply workMutation, afterCommit func()) (_ json.RawMessage, retErr error) {
	if operation := workTraceOperation(kind); operation != "" {
		var finish func(string)
		ctx, finish = s.telemetry.startOperation(ctx, operation, b.Role)
		defer func() { finish(operationOutcome(retErr, "committed")) }()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if strings.TrimSpace(operationID) == "" {
		return nil, problem("invalid_argument", "operationId is required")
	}
	if requireBinding {
		if err := checkBinding(ctx, tx, b); err != nil {
			return nil, err
		}
	}
	result, err := apply(ctx, tx, b)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, storageError()
	}
	if afterCommit != nil {
		afterCommit()
	}
	switch kind {
	case "submit_report":
		commitGate("report_after_commit")
	case "ticket_update_requirements":
		commitGate("requirements_after_commit")
	case "ticket_cancel", "ticket_reopen", "issue_cancel", "issue_reopen":
		commitGate("lifecycle_after_commit")
	}
	return json.Marshal(result)
}

func workTraceOperation(tool string) string {
	switch tool {
	case "create_ticket":
		return "ticket.create"
	case "start_ticket":
		return "ticket.start"
	case "submit_report":
		return "report.submit"
	case "update_ticket":
		return "ticket.update"
	case "update_issue":
		return "issue.update"
	case "ticket_complete":
		return "ticket.complete"
	case "issue_complete":
		return "issue.complete"
	case "create_scheduled_task":
		return "scheduled_task.create"
	case "update_scheduled_task":
		return "scheduled_task.update"
	case "delete_scheduled_task":
		return "scheduled_task.delete"
	default:
		return ""
	}
}

func currentIssue(ctx context.Context, tx *sql.Tx, b SessionBinding) (Issue, error) {
	t, err := readIssue(ctx, tx, b.OwnerID)
	if err != nil {
		return t, err
	}
	if t.Status != "active" {
		return t, problem("failed_precondition", "Issue must be active")
	}
	return t, nil
}

func issueTicket(ctx context.Context, tx *sql.Tx, b SessionBinding, id string) (Ticket, error) {
	var ticket Ticket
	if id == "" {
		return ticket, problem("invalid_argument", "ticketId is required")
	}
	ticket, err := readTicket(ctx, tx, id, entticket.IssueIDEQ(b.OwnerID))
	if err == nil {
		markMCPTicketTarget(ctx, ticket.ID)
	}
	return ticket, err
}

func checkRevision(id string, expected, current int) error {
	if expected < 1 {
		return problem("invalid_argument", "expectedRevision is required")
	}
	if expected != current {
		return &Error{Code: "conflict", Message: "revision changed; read current state", Resource: id, CurrentRevision: current}
	}
	return nil
}

func terminal(status string) bool {
	return status == "completed" || status == "canceled"
}

func validateMaterials(ctx context.Context, tx *sql.Tx, issueID string, materials []Material) error {
	for _, m := range materials {
		if (m.URI == "") == (m.MessageID == "") || (m.URI != "" && strings.TrimSpace(m.URI) == "") || (m.MessageID != "" && strings.TrimSpace(m.MessageID) == "") {
			return problem("invalid_argument", "each material requires exactly one of uri or messageId")
		}
		if m.MessageID != "" {
			var scoped bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM issue_message_history WHERE issue_id=? AND message_id=?)", issueID, m.MessageID).Scan(&scoped); err != nil {
				return storageError()
			}
			if !scoped {
				return problem("not_found", "material Message not found in Issue scope")
			}
		}
	}
	return nil
}

func (s *Store) createTicket(r CreateTicketRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		key := creationKey("ticket", b.ID, r.OperationID)
		digest := creationDigest(r)
		tickets := entClientForTx(tx).Ticket
		if id, err := ticketCreationReplay(ctx, tickets, key, digest); err != nil {
			return nil, err
		} else if id != "" {
			ticket, err := issueTicket(ctx, tx, b, id)
			if err != nil || !r.Start {
				return WorkReceipt{Ticket: ticket}, err
			}
			original, err := readBinding(ctx, entClientForTx(tx).SessionBinding,
				sessionbinding.RoleEQ("ticket"), sessionbinding.OwnerIDEQ(id), sessionbinding.GenerationEQ(1))
			return WorkReceipt{Ticket: ticket, SessionBinding: &original}, err
		}
		t, err := currentIssue(ctx, tx, b)
		if err != nil {
			return nil, err
		}
		if err := validateGoal(r.Goal); err != nil {
			return nil, err
		}
		workspace := r.Workspace
		if workspace == "" {
			workspace = t.Workspace
		}
		if strings.TrimSpace(r.Title) == "" {
			return nil, problem("invalid_argument", "title is required")
		}
		if !filepath.IsAbs(workspace) {
			return nil, problem("invalid_argument", "workspace must be an absolute path")
		}
		profile, err := s.config.Sessions.Ticket.ticketProfile(r.Template)
		if err != nil {
			return nil, err
		}
		if err := validateMaterials(ctx, tx, t.ID, r.Materials); err != nil {
			return nil, err
		}
		at := now()
		ticket := Ticket{
			IssueID: t.ID, Title: r.Title, Requirements: r.Goal, Workspace: filepath.Clean(workspace),
			Template: r.Template, ExecutionProfile: profile, Materials: r.Materials, Status: "pending", Revision: 1, RequirementsRevision: 1, CreatedAt: at, UpdatedAt: at,
		}
		if err := checkWorkspace(ticket.Workspace); err != nil {
			return nil, err
		}
		// Allocate and return the per-Issue number in one SQLite statement.
		var number int64
		if err := tx.QueryRowContext(ctx, `UPDATE issues SET ticket_number=ticket_number+1
 WHERE id=? RETURNING ticket_number`, t.ID).Scan(&number); err != nil {
			return nil, storageError()
		}
		row, err := tickets.Create().SetIssueID(t.ID).SetNumber(number).SetCreatedAt(at).SetBody([]byte("{}")).
			SetCreationKey(key).SetCreationDigest(digest).Save(ctx)
		if err != nil {
			return nil, storageError()
		}
		stored, err := tickets.Query().Where(entticket.IDEQ(row.ID)).Select(entticket.FieldBusinessID).Only(ctx)
		if err != nil || stored.BusinessID == "" {
			return nil, storageError()
		}
		ticket.ID = stored.BusinessID
		if err := ticketCreation.save(ctx, tx, ticket.ID, 1); err != nil {
			return nil, err
		}
		markMCPTicketTarget(ctx, ticket.ID)
		if err := recordTicketEvent(ctx, tx, ticket, "ticket_created", ticket.Title); err != nil {
			return nil, err
		}
		if r.Start {
			return s.scheduleTicket(ctx, tx, ticket, eventIdentity{Kind: "issue", IssueID: b.OwnerID})
		}
		if err := saveTicket(ctx, tx, &ticket); err != nil {
			return nil, err
		}
		return WorkReceipt{Ticket: ticket}, nil
	}
}

func checkWorkspace(path string) error {
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return problem("invalid_argument", "workspace must be an existing directory")
	}
	return nil
}

func (s *Store) startTicket(r StartTicketRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		ticket, err := editableTicket(ctx, tx, b, r.TicketID, r.ExpectedRevision)
		if err != nil {
			return nil, err
		}
		if err := checkWorkspace(ticket.Workspace); err != nil {
			return nil, err
		}
		if ticket.CurrentSessionBindingID != "" {
			return nil, problem("conflict", "Ticket already has a current SessionBinding")
		}
		if r.Template != nil {
			ticket.ExecutionProfile, err = s.config.Sessions.Ticket.ticketProfile(*r.Template)
			if err != nil {
				return nil, err
			}
			ticket.Template = *r.Template
		}
		if err := resolveBlockers(ctx, tx, &ticket, r.Resolve); err != nil {
			return nil, err
		}
		return s.scheduleTicket(ctx, tx, ticket, eventIdentity{Kind: "issue", IssueID: b.OwnerID})
	}
}

func (s *Store) scheduleTicket(ctx context.Context, tx *sql.Tx, ticket Ticket, sender eventIdentity) (WorkReceipt, error) {
	if ticket.CurrentSessionBindingID != "" {
		return WorkReceipt{}, problem("conflict", "Ticket already has a current SessionBinding")
	}
	if len(ticket.Blockers) != 0 {
		return WorkReceipt{}, problem("failed_precondition", "starting a Ticket requires resolving its blockers")
	}
	previous, err := previousTicketBinding(ctx, tx, ticket.ID)
	if err != nil {
		return WorkReceipt{}, err
	}
	at := now()
	b, err := s.createTicketBinding(ctx, tx, ticket, previous, at)
	if err != nil {
		return WorkReceipt{}, err
	}
	ticket.Status = "active"
	ticket.Revision++
	ticket.UpdatedAt, ticket.CurrentSessionBindingID = at, b.ID
	if err := saveTicket(ctx, tx, &ticket); err != nil {
		return WorkReceipt{}, err
	}
	payload, err := json.Marshal(map[string]any{
		"issueId": ticket.IssueID, "ticketId": ticket.ID,
		"materials": ticket.Materials, "completion": ticket.Completion,
		"instruction": "Use get_ticket to read the current goal and materials as needed. Check existing workspace results before repeating work. Verify the result and submit a Report.",
	})
	if err != nil {
		return WorkReceipt{}, err
	}
	err = enqueueInternalEvent(ctx, tx, internalEvent{
		ID: b.StartEventID, Kind: ticketSessionStarted,
		Sender:       sender,
		Recipient:    eventIdentity{Kind: "ticket", TicketID: ticket.ID},
		InternalInfo: payload, Refs: []eventReference{ticketGoalRef(ticket)},
	})
	return WorkReceipt{Ticket: ticket, SessionBinding: &b}, err
}

func saveTicket(ctx context.Context, tx *sql.Tx, ticket *Ticket) error {
	at, err := nextUpdatedAt(ctx, tx, ticket.CreatedAt)
	if err != nil {
		return err
	}
	ticket.UpdatedAt = at
	body, err := json.Marshal(ticket)
	if err != nil {
		return storageError()
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tickets SET body=?,updated_at=? WHERE id=?", body, at, ticket.ID); err != nil {
		return storageError()
	}
	return nil
}

func (r CompleteRequest) completion(b SessionBinding, at string) (*Completion, error) {
	if strings.TrimSpace(r.Reason) == "" || len(r.Evidence) == 0 {
		return nil, problem("invalid_argument", "completion requires a reason and evidence references")
	}
	for _, ref := range r.Evidence {
		if strings.TrimSpace(ref) == "" {
			return nil, problem("invalid_argument", "evidence references must not be empty")
		}
	}
	return &Completion{Reason: r.Reason, Evidence: r.Evidence, SessionBindingID: b.ID, CompletedAt: at}, nil
}

// Report IDs in completion evidence identify a specific Ticket and goal.
var reportIDPattern = regexp.MustCompile(`^(mass-i[1-9]\d*-t[1-9]\d*)-r[1-9]\d*$`)

func completeTicket(r CompleteTicketRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		if _, err := currentIssue(ctx, tx, b); err != nil {
			return nil, err
		}
		ticket, err := issueTicket(ctx, tx, b, r.TicketID)
		if err != nil {
			return nil, err
		}
		if err := checkRevision(ticket.ID, r.ExpectedRevision, ticket.Revision); err != nil {
			return nil, err
		}
		if terminal(ticket.Status) {
			return nil, problem("failed_precondition", "Ticket is already terminal")
		}
		at := now()
		ticket.Completion, err = r.completion(b, at)
		if err != nil {
			return nil, err
		}
		for _, ref := range r.Evidence {
			if reportIDPattern.MatchString(ref) {
				report, ok := ticket.findReport(ref)
				if !ok || !reportIsCurrent(report, ticket) {
					return nil, problem("failed_precondition", "Report evidence must belong to this Ticket's current Session and goal")
				}
			}
		}
		var x *SessionBinding
		if ticket.CurrentSessionBindingID != "" {
			retired, err := retireTicketBinding(ctx, tx, ticket, at, false)
			if err != nil {
				return nil, err
			}
			x = &retired
		}
		previousStatus := ticket.Status
		ticket.Status, ticket.UpdatedAt, ticket.CurrentSessionBindingID = "completed", at, ""
		ticket.Revision++
		if err := saveTicketLifecycleTransition(ctx, tx, &ticket, previousStatus); err != nil {
			return nil, err
		}
		return WorkReceipt{Ticket: ticket, SessionBinding: x}, nil
	}
}

func completeIssue(r CompleteRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		t, err := currentIssue(ctx, tx, b)
		if err != nil {
			return nil, err
		}
		if err := checkRevision(t.ID, r.ExpectedRevision, t.Revision); err != nil {
			return nil, err
		}
		at := now()
		t.Completion, err = r.completion(b, at)
		if err != nil {
			return nil, err
		}
		var unfinished bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 "+unfinishedTicketsInIssue+")", t.ID).Scan(&unfinished); err != nil {
			return nil, storageError()
		}
		if unfinished {
			return nil, problem("failed_precondition", "every Ticket must be terminal before Issue completion")
		}
		if err := validateIssueReportEvidence(ctx, tx, t.ID, r.Evidence); err != nil {
			return nil, err
		}
		t.Status, t.UpdatedAt = "completed", at
		t.Revision++
		if err := closeIssueScheduledTasks(ctx, tx, t.ID, t.LifecycleGeneration, at); err != nil {
			return nil, err
		}

		if err := saveIssue(ctx, tx, &t); err != nil {
			return nil, err
		}
		return t, nil
	}
}

func validateIssueReportEvidence(ctx context.Context, tx *sql.Tx, issueID string, evidence []string) error {
	for _, ref := range evidence {
		match := reportIDPattern.FindStringSubmatch(ref)
		if match == nil {
			continue
		}
		ticket, err := readTicket(ctx, tx, match[1], entticket.IssueIDEQ(issueID))
		if err != nil && errorCode(err) != "not_found" {
			return err
		}
		report, found := ticket.findReport(ref)
		// The accepted Session is retired. Current status and its recorded
		// acceptance link the Report to this Ticket's latest completed work.
		if !found || report.Historical || report.Revision != ticket.RequirementsRevision ||
			ticket.Status != "completed" || ticket.Completion == nil ||
			!slices.Contains(ticket.Completion.Evidence, ref) {
			return problem("failed_precondition", "Report evidence must be accepted for the current goal of a completed Ticket in this Issue")
		}
	}
	return nil
}
