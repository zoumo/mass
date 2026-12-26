package server

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const watchdogMaxTextBytes = 1500

type watchdogActivity struct {
	EventID string `json:"eventId"`
	Kind    string `json:"kind"`
	At      string `json:"at"`
	Summary string `json:"summary,omitempty"`
}

type watchdogEvidence struct {
	Delivery      sessionpkg.WatchdogDelivery `json:"delivery"`
	ObservedAt    time.Time                   `json:"observedAt"`
	TicketTitle   string                      `json:"ticketTitle"`
	Reply         string                      `json:"reply"`
	IssueActivity []watchdogActivity          `json:"recentIssueActivity"`
}

// A new request or a later reply supersedes this candidate, even if still
// queued. Neither a supplement nor a PR registration settles the exchange.
const watchdogCurrentReply = ` FROM session_bindings b
 JOIN work_items t ON t.type='ticket' AND t.id=b.owner_id AND b.retired_at IS NULL
 JOIN work_items i ON i.type='issue' AND i.id=t.parent_id
 JOIN internal_events e ON e.seq=(SELECT max(reply.seq) FROM internal_events reply WHERE reply.kind='ticket_reply'
 AND reply.sender_kind='ticket' AND reply.sender_id=t.id AND reply.internal_info->>'$.sessionBindingId'=b.id)
 JOIN internal_events request ON request.event_id=e.internal_info->>'$.dispatchEventId'
 AND request.receiver_kind='ticket' AND request.receiver_id=t.id AND request.seq<e.seq
 AND request.kind IN ('ticket_session_started','ticket_session_update')
 AND request.attempts->>'$[#-1].bindingId'=b.id AND request.delivery_status IN ('sent','dispatching')
 WHERE b.role='ticket' AND b.state<>'revoked'
 AND e.kind='ticket_reply' AND e.sender_kind='ticket' AND e.sender_id=t.id
 AND e.receiver_kind='issue' AND e.receiver_id=i.id AND e.internal_info->>'$.sessionBindingId'=b.id
 AND e.delivery_status='sent' AND t.status='active' AND i.status IN ('active','blocked')
 AND NOT EXISTS (SELECT 1 FROM internal_events work WHERE work.receiver_kind='ticket'
 AND work.receiver_id=t.id AND work.kind IN ('ticket_session_started','ticket_session_update')
 AND work.seq>request.seq AND work.delivery_status IN ('pending','dispatching','sent'))`

func (s *Store) watchdogDeliveries(ctx context.Context, cutoff time.Time) ([]sessionpkg.WatchdogDelivery, error) {
	rows, err := s.database().QueryContext(ctx, `SELECT e.event_id,e.receiver_id,e.sender_id,e.sent_at`+watchdogCurrentReply+
		` AND julianday(e.sent_at)<=julianday(?)`, cutoff.UTC().Format(model.UTCTimestamp))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var deliveries []sessionpkg.WatchdogDelivery
	for rows.Next() {
		var d sessionpkg.WatchdogDelivery
		var at string
		if err := rows.Scan(&d.EventID, &d.IssueID, &d.TicketID, &at); err != nil {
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
	sort.Slice(deliveries, func(i, j int) bool {
		a, b := deliveries[i], deliveries[j]
		return a.SentAt.Before(b.SentAt) || a.SentAt.Equal(b.SentAt) && a.EventID < b.EventID
	})
	return deliveries, nil
}

func (s *Server) collectWatchdogEvidence(ctx context.Context, observed time.Time) (*watchdogEvidence, error) {
	deliveries, err := s.store.watchdogDeliveries(ctx, observed.Add(-watchdogReplyAge))
	if err != nil {
		return nil, err
	}
	for _, d := range deliveries {
		activity, err := s.store.watchdogActivity(ctx, d.IssueID)
		if err != nil {
			return nil, err
		}
		evidence := watchdogEvidence{Delivery: d, ObservedAt: observed, IssueActivity: activity}
		// Recheck ownership and the latest request after collecting activity.
		err = s.store.database().QueryRowContext(ctx, `SELECT coalesce(t.title,''),
 coalesce(e.content->>'$.data.text',e.content,'')`+watchdogCurrentReply+` AND e.event_id=?`, d.EventID).Scan(&evidence.TicketTitle, &evidence.Reply)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		evidence.TicketTitle = excerpt(evidence.TicketTitle)
		evidence.Reply = excerpt(evidence.Reply)
		return &evidence, nil
	}
	return nil, nil
}

func (s *Store) watchdogActivity(ctx context.Context, issueID string) ([]watchdogActivity, error) {
	rows, err := s.database().QueryContext(ctx, `SELECT event_id,kind,created_at,coalesce(content->>'$.data.text',content,'')
 FROM internal_events WHERE (sender_kind='issue' AND sender_id=?1) OR (receiver_kind='issue' AND receiver_id=?1)
 ORDER BY seq DESC LIMIT 10`, issueID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var activity []watchdogActivity
	for rows.Next() {
		var e watchdogActivity
		if err := rows.Scan(&e.EventID, &e.Kind, &e.At, &e.Summary); err != nil {
			return nil, err
		}
		e.Summary = excerpt(e.Summary)
		activity = append(activity, e)
	}
	return activity, rows.Err()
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
