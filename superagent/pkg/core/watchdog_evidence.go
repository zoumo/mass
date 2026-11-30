package core

import (
	"context"
	"encoding/json"
	"errors"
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
		TopicID string `json:"topic_id"`
	} `json:"recipient"`
	Refs []struct {
		Kind         string `json:"kind"`
		ID           string `json:"id"`
		IssueID      string `json:"issue_id"`
		GoalRevision int    `json:"goal_revision"`
	} `json:"refs"`
}

type watchdogActivity struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	At       string `json:"at"`
	IssueID  string `json:"issueId,omitempty"`
	ReportID string `json:"reportId,omitempty"`
	EventID  string `json:"eventId,omitempty"`
	Status   string `json:"status,omitempty"`
	Title    string `json:"title,omitempty"`
	Summary  string `json:"summary,omitempty"`
}

type watchdogEvidence struct {
	Delivery      WatchdogDelivery   `json:"delivery"`
	ObservedAt    time.Time          `json:"observedAt"`
	Issue         IssueSummary       `json:"issue"`
	Report        Report             `json:"report"`
	Notification  watchdogEvent      `json:"notification"`
	TopicActivity []watchdogActivity `json:"recentTopicActivity"`
}

func (s *Server) collectWatchdogEvidence(ctx context.Context, observed time.Time) (*watchdogEvidence, error) {
	query := QueryRequest{Collection: "reports", Limit: 50, preview: true, watchdogReports: true}
	var candidates []watchdogCandidate
	seen := make(map[string]bool)
	for {
		reports, err := s.store.listScoped(ctx, query, nil, nil)
		if err != nil {
			return nil, err
		}
		for _, item := range reports.Items {
			var report watchdogReport
			if err := json.Unmarshal(item, &report); err != nil {
				return nil, err
			}
			if !report.eligible() {
				continue
			}
			notification, err := s.watchdogNotification(ctx, report, observed)
			if err != nil {
				return nil, err
			}
			if notification == nil {
				continue
			}
			delivery := WatchdogDelivery{
				IssueID: report.IssueID, TopicID: report.TopicID, GoalRevision: report.Revision,
				ReportID: report.ID, EventID: notification.ID, SentAt: notification.SentAt.UTC(),
			}
			candidates = append(candidates, watchdogCandidate{delivery: delivery, notification: *notification})
		}
		if reports.NextCursor == "" {
			break
		}
		if seen[reports.NextCursor] {
			return nil, errors.New("reports page repeated a cursor")
		}
		seen[reports.NextCursor] = true
		query.Cursor = reports.NextCursor
	}
	sort.Slice(candidates, func(i, j int) bool { return earlier(candidates[i].delivery, candidates[j].delivery) })
	for _, candidate := range candidates {
		selected, err := s.collectWatchdogCandidate(ctx, observed, candidate)
		if selected != nil || err != nil {
			return selected, err
		}
	}
	return nil, nil
}

type watchdogCandidate struct {
	delivery     WatchdogDelivery
	notification watchdogEvent
}

func (s *Server) collectWatchdogCandidate(ctx context.Context, observed time.Time, candidate watchdogCandidate) (*watchdogEvidence, error) {
	delivery := candidate.delivery
	var report watchdogReport
	raw, err := s.store.getIssueReport(ctx, delivery.IssueID, delivery.ReportID, nil, false)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, err
	}
	if !report.eligible() || report.ID != delivery.ReportID || report.EventID != delivery.EventID ||
		report.IssueID != delivery.IssueID || report.TopicID != delivery.TopicID || report.Revision != delivery.GoalRevision {
		return nil, nil
	}
	issue, err := s.watchdogIssue(ctx, delivery.IssueID)
	if err != nil || !issueMatches(issue, report) {
		return nil, err
	}
	activity, err := s.store.topicActivity(ctx, url.Values{"topicId": {delivery.TopicID}, "limit": {"10"}})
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
	// Read acceptance and goal facts again after the activity fetch.
	issue, err = s.watchdogIssue(ctx, delivery.IssueID)
	if err != nil || !issueMatches(issue, report) {
		return nil, err
	}
	selected := &watchdogEvidence{
		Delivery: delivery, ObservedAt: observed, Issue: issue, Report: report.Report,
		Notification: candidate.notification, TopicActivity: recent,
	}
	selected.boundText()
	return selected, nil
}

func (s *Server) watchdogIssue(ctx context.Context, id string) (IssueSummary, error) {
	var issue IssueSummary
	raw, err := s.store.issueSummary(ctx, id)
	if err != nil {
		return issue, err
	}
	err = json.Unmarshal(raw, &issue)
	return issue, err
}

func (s *Server) watchdogNotification(ctx context.Context, report watchdogReport, observed time.Time) (*watchdogEvent, error) {
	var event watchdogEvent
	raw, err := s.coreRecord(ctx, "internal-events", report.EventID, false, false)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil, err
	}
	if event.ID != report.EventID || event.Kind != "report_submitted" || event.Status != "sent" ||
		event.Recipient.Kind != "topic" || event.Recipient.TopicID != report.TopicID ||
		event.SentAt.IsZero() || event.SentAt.After(observed.Add(-watchdogReportAge)) {
		return nil, nil
	}
	for i, ref := range event.Refs {
		if ref.Kind == "report" && ref.ID == report.ID && ref.IssueID == report.IssueID && ref.GoalRevision == report.Revision {
			event.Refs = event.Refs[i : i+1]
			return &event, nil
		}
	}
	return nil, nil
}

func (r watchdogReport) eligible() bool {
	return r.Current && !r.Historical && r.Kind == "ready" && r.Revision > 0 &&
		r.ID != "" && r.IssueID != "" && r.TopicID != "" && r.EventID != "" && r.SessionBindingID != ""
}

func issueMatches(i IssueSummary, r watchdogReport) bool {
	return i.ID == r.IssueID && i.TopicID == r.TopicID && i.GoalRevision == r.Revision &&
		i.CurrentSessionBindingID == r.SessionBindingID && i.Status == "active" && !i.Completed && !i.Blocked
}

func earlier(a, b WatchdogDelivery) bool {
	order := a.SentAt.Compare(b.SentAt)
	return order < 0 || order == 0 && a.ReportID < b.ReportID
}

func (e *watchdogEvidence) boundText() {
	e.Issue.Title, e.Issue.Goal = excerpt(e.Issue.Title), excerpt(e.Issue.Goal)
	e.Report.Summary, e.Report.Details = excerpt(e.Report.Summary), excerpt(e.Report.Details)
	e.Report.Evidence = boundItems(e.Report.Evidence)
	e.Report.Questions = boundItems(e.Report.Questions)
	for i := range e.TopicActivity {
		entry := &e.TopicActivity[i]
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
