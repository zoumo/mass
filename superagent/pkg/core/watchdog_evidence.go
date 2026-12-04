package core

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const watchdogMaxTextBytes = 1500

type watchdogReport struct {
	Report
	Current bool `json:"current"`
}

type watchdogEvent struct {
	ID        string    `json:"event_id"`
	Kind      string    `json:"kind"`
	Status    string    `json:"status"`
	SentAt    time.Time `json:"sentAt"`
	Recipient struct {
		Kind    string `json:"kind"`
		IssueID string `json:"issue_id"`
	} `json:"recipient"`
	Refs []struct {
		Kind         string `json:"kind"`
		ID           string `json:"id"`
		TicketID     string `json:"ticket_id"`
		GoalRevision int    `json:"goal_revision"`
	} `json:"refs"`
}

type watchdogActivity struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	At       string `json:"at"`
	TicketID string `json:"ticketId,omitempty"`
	ReportID string `json:"reportId,omitempty"`
	EventID  string `json:"eventId,omitempty"`
	Status   string `json:"status,omitempty"`
	Title    string `json:"title,omitempty"`
	Summary  string `json:"summary,omitempty"`
}

type watchdogEvidence struct {
	Delivery      WatchdogDelivery   `json:"delivery"`
	ObservedAt    time.Time          `json:"observedAt"`
	Ticket        TicketSummary      `json:"ticket"`
	Report        Report             `json:"report"`
	Notification  watchdogEvent      `json:"notification"`
	IssueActivity []watchdogActivity `json:"recentIssueActivity"`
}

// Scan delivery references only. SQLite's date function provides a coarse
// cutoff for RFC3339 timestamps with variable fractional precision. Use the
// parsed instant for the exact age and priority before consulting any Ticket.
const watchdogNoticesSQL = `SELECT event_id,recipient->>'$.issue_id',refs->>'$[0].ticket_id',
 refs->>'$[0].id',refs->>'$[0].goal_revision',sent_at FROM internal_events
 WHERE kind='report_submitted' AND status='sent' AND recipient->>'$.kind'='issue'
 AND refs->>'$[0].kind'='report' AND julianday(sent_at)<=julianday(?)
 AND recipient->>'$.issue_id'<>'' AND refs->>'$[0].ticket_id'<>'' AND refs->>'$[0].id'<>'' AND refs->>'$[0].goal_revision'>0`

func (s *Store) watchdogDeliveries(ctx context.Context, cutoff time.Time) ([]WatchdogDelivery, error) {
	rows, err := s.db.QueryContext(ctx, watchdogNoticesSQL, cutoff.UTC().Format(utcTimestamp))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var deliveries []WatchdogDelivery
	for rows.Next() {
		var d WatchdogDelivery
		var at string
		if err := rows.Scan(&d.EventID, &d.IssueID, &d.TicketID, &d.ReportID, &d.GoalRevision, &at); err != nil {
			return nil, err
		}
		d.SentAt, err = time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, err
		}
		if !d.SentAt.After(cutoff) {
			d.SentAt = d.SentAt.UTC()
			deliveries = append(deliveries, d)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(deliveries, func(i, j int) bool { return earlier(deliveries[i], deliveries[j]) })
	return deliveries, nil
}

// Multiple notices can refer to one long-lived Ticket. Read its history once
// on demand and retain only verified candidate event IDs until the check ends.
const watchdogReadyEventsSQL = `SELECT d.event_id FROM tickets i ` + reportEventJoin + `
 WHERE i.id=? AND i.body->>'$.status'='active' AND i.body->>'$.completion' IS NULL
 AND coalesce(json_array_length(i.body,'$.blockers'),0)=0
 AND r.value->>'$.kind'='ready' AND r.value->>'$.historical'=0
 AND r.value->>'$.goalRevision'=i.body->>'$.goalRevision'
 AND r.value->>'$.sessionBindingId'=i.body->>'$.currentSessionBindingId'
 AND d.kind='report_submitted' AND d.status='sent' AND d.recipient->>'$.kind'='issue' AND d.refs->>'$[0].kind'='report'`

func (s *Store) watchdogReadyEvents(ctx context.Context, ticketID string, ready map[string]bool) error {
	rows, err := s.db.QueryContext(ctx, watchdogReadyEventsSQL, ticketID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var eventID string
		if err := rows.Scan(&eventID); err != nil {
			return err
		}
		ready[eventID] = true
	}
	return rows.Err()
}

func (s *Server) collectWatchdogEvidence(ctx context.Context, observed time.Time) (*watchdogEvidence, error) {
	deliveries, err := s.store.watchdogDeliveries(ctx, observed.Add(-watchdogReportAge))
	if err != nil {
		return nil, err
	}
	checked, ready := make(map[string]bool), make(map[string]bool)
	for _, delivery := range deliveries {
		if !checked[delivery.TicketID] {
			if err := s.store.watchdogReadyEvents(ctx, delivery.TicketID, ready); err != nil {
				return nil, err
			}
			checked[delivery.TicketID] = true
		}
		if ready[delivery.EventID] {
			selected, err := s.collectWatchdogCandidate(ctx, observed, delivery)
			if selected != nil || err != nil {
				return selected, err
			}
		}
	}
	return nil, nil
}

func (s *Server) collectWatchdogCandidate(ctx context.Context, observed time.Time, delivery WatchdogDelivery) (*watchdogEvidence, error) {
	var report watchdogReport
	raw, err := s.store.getTicketReport(ctx, delivery.TicketID, delivery.ReportID, nil, false)
	if errorCode(err) == "not_found" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, err
	}
	if !report.eligible() || report.ID != delivery.ReportID || report.EventID != delivery.EventID ||
		report.TicketID != delivery.TicketID || report.IssueID != delivery.IssueID || report.Revision != delivery.GoalRevision {
		return nil, nil
	}
	ticket, err := s.watchdogTicket(ctx, delivery.TicketID)
	if err != nil || !ticketMatches(ticket, report) {
		return nil, err
	}
	activity, err := s.store.issueActivity(ctx, url.Values{"issueId": {delivery.IssueID}, "limit": {"10"}})
	if err != nil {
		return nil, err
	}
	recent := make([]watchdogActivity, 0, len(activity.Items))
	for _, item := range activity.Items {
		var entry watchdogActivity
		if err := json.Unmarshal(item, &entry); err != nil {
			return nil, err
		}
		recent = append(recent, entry)
	}
	notification, err := s.watchdogNotification(ctx, report, observed)
	if err != nil || notification == nil || !notification.SentAt.Equal(delivery.SentAt) {
		return nil, err
	}
	// Read acceptance and goal facts again after the activity fetch.
	ticket, err = s.watchdogTicket(ctx, delivery.TicketID)
	if err != nil || !ticketMatches(ticket, report) {
		return nil, err
	}
	selected := &watchdogEvidence{
		Delivery: delivery, ObservedAt: observed, Ticket: ticket, Report: report.Report,
		Notification: *notification, IssueActivity: recent,
	}
	selected.boundText()
	return selected, nil
}

func (s *Server) watchdogTicket(ctx context.Context, id string) (TicketSummary, error) {
	var ticket TicketSummary
	raw, err := s.store.ticketSummary(ctx, id)
	if errorCode(err) == "not_found" {
		return ticket, nil
	}
	if err != nil {
		return ticket, err
	}
	err = json.Unmarshal(raw, &ticket)
	return ticket, err
}

func (s *Server) watchdogNotification(ctx context.Context, report watchdogReport, observed time.Time) (*watchdogEvent, error) {
	var event watchdogEvent
	raw, err := s.coreRecord(ctx, "internal-events", report.EventID, false, false)
	if errorCode(err) == "not_found" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil, err
	}
	if event.ID != report.EventID || event.Kind != "report_submitted" || event.Status != "sent" ||
		event.Recipient.Kind != "issue" || event.Recipient.IssueID != report.IssueID ||
		event.SentAt.IsZero() || event.SentAt.After(observed.Add(-watchdogReportAge)) {
		return nil, nil
	}
	for i, ref := range event.Refs {
		if ref.Kind == "report" && ref.ID == report.ID && ref.TicketID == report.TicketID && ref.GoalRevision == report.Revision {
			event.Refs = event.Refs[i : i+1]
			return &event, nil
		}
	}
	return nil, nil
}

func (r watchdogReport) eligible() bool {
	return r.Current && !r.Historical && r.Kind == "ready" && r.Revision > 0 &&
		r.ID != "" && r.TicketID != "" && r.IssueID != "" && r.EventID != "" && r.SessionBindingID != ""
}

func ticketMatches(i TicketSummary, r watchdogReport) bool {
	return i.ID == r.TicketID && i.IssueID == r.IssueID && i.GoalRevision == r.Revision &&
		i.CurrentSessionBindingID == r.SessionBindingID && i.Status == "active" && !i.Completed && !i.Blocked
}

func earlier(a, b WatchdogDelivery) bool {
	order := a.SentAt.Compare(b.SentAt)
	return order < 0 || order == 0 && a.ReportID < b.ReportID
}

func (e *watchdogEvidence) boundText() {
	e.Ticket.Title, e.Ticket.Goal = excerpt(e.Ticket.Title), excerpt(e.Ticket.Goal)
	e.Report.Summary, e.Report.Details = excerpt(e.Report.Summary), excerpt(e.Report.Details)
	e.Report.Evidence = boundItems(e.Report.Evidence)
	e.Report.Questions = boundItems(e.Report.Questions)
	for i := range e.IssueActivity {
		entry := &e.IssueActivity[i]
		entry.Title, entry.Summary = excerpt(entry.Title), excerpt(entry.Summary)
	}
}

func boundItems(items []string) []string {
	items = items[:min(5, len(items))]
	for i := range items {
		items[i] = excerpt(items[i])
	}
	return items
}

func excerpt(text string) string {
	if len(text) <= watchdogMaxTextBytes {
		return text
	}
	end := watchdogMaxTextBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return strings.TrimSpace(text[:end]) + "…"
}
