package core

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

// WorkEventID identifies the current request across its reminder. ExecutionEventID
// and AttemptID identify the input whose activity can advance this observation.
type WorkObservation struct {
	ExecutionEventID string   `json:"executionEventId"`
	ActivityObserved bool     `json:"activityObserved"`
	WorkEventID      string   `json:"workEventId"`
	ReplyEventID     string   `json:"replyEventId,omitempty"`
	ReplyState       string   `json:"replyState"`
	SessionBindingID string   `json:"sessionBindingId"`
	Generation       int      `json:"generation"`
	SessionID        string   `json:"sessionId"`
	SessionUID       string   `json:"sessionUid"`
	AttemptID        string   `json:"attemptId"`
	Provider         string   `json:"provider,omitempty"`
	WorkID           string   `json:"workId,omitempty"`
	State            string   `json:"state"`
	ObservedAt       string   `json:"observedAt"`
	Continuous       bool     `json:"continuous"`
	ObservationGap   string   `json:"observationGap,omitempty"`
	End              *WorkEnd `json:"end,omitempty"`
}

type WorkEnd struct {
	EventID string `json:"eventId"`
	At      string `json:"at"`
	Reason  string `json:"reason"`
}

func (o *WorkObservation) inProgress() bool {
	return o.State == "observing"
}

func (o *WorkObservation) loseContinuity(reason string) {
	o.State, o.ObservedAt, o.Continuous, o.ObservationGap = "unknown", now(), false, reason
}

func recoverTicketObservations(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,
 '$.workObservation.state','unknown','$.workObservation.observedAt',?,'$.workObservation.continuous',json('false'),
 '$.workObservation.observationGap','core_observation_interrupted')
 WHERE role='ticket' AND state<>'revoked' AND body->>'$.workObservation.state'='observing'
 AND body->>'$.workObservation.replyState' IN ('waiting','reminded')`, now())
	return err
}

// Only an accepted input can replace the current request. A cancellation or
// block racing the RPC has already fenced its event in the same database.
func settleTicketObservation(ctx context.Context, tx *sql.Tx, observation *WorkObservation) error {
	var accepted bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM internal_events
 WHERE event_id=? AND delivery_status='sent'
 AND NOT EXISTS (SELECT 1 FROM internal_events newer
 WHERE newer.receiver_kind='ticket' AND newer.receiver_id=internal_events.receiver_id
 AND newer.seq>internal_events.seq AND newer.kind IN ('ticket_session_started','ticket_session_update','reply_reminder')
 AND newer.delivery_status='sent')
 AND EXISTS (
 SELECT 1 FROM json_each(attempts) a WHERE a.value->>'$.id'=?
 AND (a.value->>'$.outcome'='delivered' OR a.value->>'$.confirmedBy'='history')))`, observation.ExecutionEventID, observation.AttemptID).Scan(&accepted)
	if err != nil || !accepted {
		return err
	}
	b, err := loadTicketBinding(ctx, tx, observation.SessionBindingID)
	if err != nil {
		return err
	}
	if b.State != "ready" || !observation.matches(b) {
		return nil
	}
	if previous := b.WorkObservation; previous != nil && previous.AttemptID == observation.AttemptID {
		return nil
	}
	if b.ReminderEventID == observation.ExecutionEventID {
		if b.WorkObservation == nil || b.WorkObservation.ReplyState != "reminded" {
			return nil
		}
		observation.WorkEventID = b.WorkObservation.WorkEventID
		observation.ReplyState = "reminded"
	} else {
		if b.ReminderEventID != "" {
			if err := supersedeInternalEvent(ctx, tx, b.ReminderEventID); err != nil {
				return err
			}
			b.ReminderEventID = ""
		}
		observation.WorkEventID = observation.ExecutionEventID
		observation.ReplyState = "waiting"
		// A reply may commit before either the RPC receipt or history
		// confirms this input. Retries keep the same work event ID.
		err := tx.QueryRowContext(ctx, `SELECT coalesce((
 SELECT event_id FROM internal_events WHERE sender_kind='ticket' AND sender_id=? AND kind=?
 AND seq>(SELECT seq FROM internal_events WHERE event_id=?)
 AND internal_info->>'$.sessionBindingId'=? AND internal_info->>'$.workEventId'=?
 ORDER BY seq DESC LIMIT 1), '')`, b.TicketID, ticketReplyKind, observation.WorkEventID,
			b.ID, observation.WorkEventID).Scan(&observation.ReplyEventID)
		if err != nil {
			return err
		}
		if observation.ReplyEventID != "" {
			observation.ReplyState = "received"
		}
	}
	b.WorkObservation = observation
	return saveBindingBody(ctx, tx, b)
}

type ticketWatch struct {
	evidence     WorkObservation
	sub          *client.Subscription
	dispatchedAt time.Time
}

func (s *Server) prepareTicketWatch(ctx context.Context, b SessionBinding, a Attempt) *ticketWatch {
	w := &ticketWatch{evidence: WorkObservation{
		SessionBindingID: b.ID, Generation: b.Generation,
		SessionID: b.SessionID, SessionUID: b.SessionUID, AttemptID: a.ID,
		Provider: b.RuntimeType,
	}}
	// The Session can become idle before its prompt call returns.
	setup, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	c, err := s.massClient()
	if err == nil {
		w.sub, err = c.SubscribeBusiness(setup, resource.SessionRef{SessionID: b.SessionID})
		if err != nil {
			_ = c.Close()
		}
	}
	return w
}

func (w *ticketWatch) recordReceipt(a Attempt, result agent.InputResult, workID string) {
	o := &w.evidence
	if a.Status != "delivered" {
		o.loseContinuity("input_work_unconfirmed")
		return
	}
	o.State, o.ObservedAt = a.Status, now()
	o.WorkID = workID
	if w.sub == nil {
		o.ObservationGap = "live_subscription_unavailable"
	} else {
		o.ActivityObserved = result == agent.InputAppliedCurrentWork
		o.State, o.Continuous = "observing", true
	}
}

func (w *ticketWatch) close() {
	if w != nil && w.sub != nil {
		_ = w.sub.Close()
	}
}

func (s *Server) stopTicketWatch(bindingID string) {
	if value, ok := s.ticketWatches.LoadAndDelete(bindingID); ok {
		value.(*ticketWatch).close()
	}
}

func (s *Server) startTicketWatch(life context.Context, b SessionBinding, w *ticketWatch, settled bool) {
	if !settled || w.evidence.WorkEventID == "" || w.evidence.State != "observing" || life.Err() != nil {
		w.close()
		return
	}
	s.ticketWatches.Store(b.ID, w)
	s.ticketWatchGroup.Go(func() {
		defer s.ticketWatches.CompareAndDelete(b.ID, w)
		defer w.close()
		w.consume(life, b, s.store)
		if life.Err() != nil {
			return
		}
		for {
			err := s.store.recordTicketObservation(life, b, w.evidence)
			if err == nil || life.Err() != nil {
				return
			}
			slog.Error("Core could not persist Ticket Session observation", "sessionBindingId", b.ID, "attemptId", w.evidence.AttemptID)
			select {
			case <-life.Done():
				return
			case <-time.After(time.Second):
			}
		}
	})
}

func (w *ticketWatch) consume(ctx context.Context, b SessionBinding, store *Store) {
	o := &w.evidence
	for {
		event, err := w.sub.Next(ctx)
		switch {
		case err != nil || w.sub.Err() != nil:
			o.loseContinuity("live_subscription_interrupted")
			return
		case event.SessionID != o.SessionID || event.Namespace != b.Namespace || event.SessionName != b.Name:
			o.loseContinuity("live_session_identity_mismatch")
			return
		case event.Replay != nil:
			continue
		case !inTicketDispatchWindow(event.Time, w.dispatchedAt):
			continue
		}
		if problem, ok := event.Payload().(events.SessionError); ok {
			switch problem.Reason {
			case "session_delivery_overloaded", "session_state_missing", "session_state_unsupported":
				o.loseContinuity("native_observation_interrupted")
				return
			}
		}
		state, ok := event.Payload().(events.StateUpdate)
		if !ok {
			continue
		}
		if state.State == events.Unknown {
			o.loseContinuity("native_session_state_unknown")
			return
		}
		if !o.matchesWork(event.Work) {
			continue
		}
		switch state.State {
		case events.Running, events.RequiresAction:
			if !o.ActivityObserved {
				o.ActivityObserved, o.ObservedAt = true, now()
				if err := store.recordTicketObservation(ctx, b, *o); err != nil {
					o.loseContinuity("activity_not_persisted")
					return
				}
			}
		case events.Idle:
			// For a new or best-effort submission, an idle from the work
			// that preceded it can arrive while the submission is in flight.
			matchedTerminal := event.Work != nil && o.WorkID != "" && event.Work.ID == o.WorkID && event.Work.Status == agent.WorkTerminal
			if matchedTerminal || (o.ActivityObserved && (state.PreviousState == events.Running || state.PreviousState == events.RequiresAction)) {
				o.State, o.ObservedAt = "ended", now()
				o.End = &WorkEnd{EventID: event.EventID, At: event.Time.Format(time.RFC3339Nano), Reason: "idle"}
				return
			}
		}
	}
}

func (o *WorkObservation) matchesWork(work *agent.WorkEvidence) bool {
	if work == nil {
		return true
	}
	if work.Child {
		return false
	}
	return o.WorkID == "" || work.ID == o.WorkID
}

func inTicketDispatchWindow(at, dispatchedAt time.Time) bool {
	// Some providers supply whole-second event timestamps. The live, ordered
	// subscription and activity transition still gate those events.
	if at.Nanosecond() == 0 {
		dispatchedAt = dispatchedAt.Truncate(time.Second)
	}
	return !at.Before(dispatchedAt)
}

const unsettledTicketExecution = `SELECT EXISTS(SELECT 1 FROM internal_events
 WHERE receiver_kind='ticket' AND receiver_id=? AND delivery_status='dispatching' AND kind<>'context_supplement')`

// A prior uncertain request still fences writer release, but only newer
// requests can invalidate the current execution's idle observation.
const newerTicketExecution = `SELECT EXISTS(SELECT 1 FROM internal_events
 WHERE receiver_kind='ticket' AND receiver_id=? AND delivery_status='dispatching' AND kind<>'context_supplement'
 AND seq>(SELECT seq FROM internal_events WHERE event_id=?))`

func (s *Store) recordTicketObservation(ctx context.Context, b SessionBinding, evidence WorkObservation) (retErr error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ticket, x, err := currentBoundTicket(ctx, tx, b)
	switch {
	case errorCode(err) == "not_found" || errorCode(err) == "stale_binding":
		return nil
	case err != nil:
		return err
	case ticket.Status != "active" || x.State != "ready" || !evidence.matches(x):
		return nil
	}
	current := x.WorkObservation
	if current == nil || !current.matches(x) || current.WorkEventID != evidence.WorkEventID || current.AttemptID != evidence.AttemptID ||
		current.ExecutionEventID != evidence.ExecutionEventID || current.State == "ended" || current.ReplyState == "unconfirmed" {
		return nil
	}
	evidence.ReplyState, evidence.ReplyEventID = current.ReplyState, current.ReplyEventID
	x.WorkObservation = &evidence
	if (evidence.End != nil || evidence.ObservationGap == "execution_unconfirmed") && current.expectsReply() {
		// A newer input may have reached MASS while Core was offline.
		// Reconcile that attempt before acting on this Session's idle state.
		var unsettled bool
		err := tx.QueryRowContext(ctx, newerTicketExecution, x.OwnerID, current.ExecutionEventID).Scan(&unsettled)
		if err != nil || unsettled {
			return err
		}

		if evidence.End == nil || evidence.ReplyState == "reminded" {
			if err := notifyTicketSilence(ctx, tx, &x, ticket); err != nil {
				return err
			}
		} else {
			var links []trace.Link
			if s.telemetry.tracesEnabled {
				links = bindingCreation.links(ctx, tx, nil, x.ID, 0)
			}
			enqueueCtx, finish := s.telemetry.startOperation(ctx, "reply.reminder", b.Role, trace.WithLinks(links...))
			defer func() { finish(operationOutcome(retErr, "queued")) }()
			if err := enqueueReplyReminder(enqueueCtx, tx, &x, ticket); err != nil {
				return err
			}
		}
	}
	if err := saveBindingBody(ctx, tx, x); err != nil {
		return err
	}
	return tx.Commit()
}

func enqueueReplyReminder(ctx context.Context, tx *sql.Tx, x *SessionBinding, ticket Ticket) error {
	x.WorkObservation.ReplyState = "reminded"
	x.ReminderEventID = creationKey("evt", replyReminderKind, x.WorkObservation.WorkEventID)
	return enqueueInternalEvent(ctx, tx, internalEvent{
		ID: x.ReminderEventID, Kind: replyReminderKind, Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "ticket", TicketID: ticket.ID},
		Content: markdownText("Your session appears to have gone idle, and Core has not received a reply for the current request. Please use `reply_issue` to share your progress, results, or any help you need. If a previous reply attempt failed, try submitting it again. Summarize what you have already done without repeating the work."),
	})
}

func (o *WorkObservation) expectsReply() bool {
	return o != nil && (o.ReplyState == "waiting" || o.ReplyState == "reminded")
}

func (o *WorkObservation) matches(b SessionBinding) bool {
	return o.SessionBindingID == b.ID && o.Generation == b.Generation &&
		o.SessionID == b.SessionID && o.SessionUID == b.SessionUID
}

// Only delivered work has an observation. Pending requests keep their own
// identity until MASS confirms delivery or the original binding is retired.
func notifyUnavailableTicket(ctx context.Context, tx *sql.Tx, b *SessionBinding) error {
	t, err := ticketForBinding(ctx, tx, *b)
	if err != nil || t.Status != "active" {
		return err
	}
	if b.WorkObservation.expectsReply() {
		if b.ReminderEventID != "" {
			if err := supersedeInternalEvent(ctx, tx, b.ReminderEventID); err != nil {
				return err
			}
		}
		b.WorkObservation.loseContinuity("session_missing")
		if err := notifyTicketSilence(ctx, tx, b, t); err != nil {
			return err
		}
	}
	var pending []string
	err = readJSON(ctx, tx, `SELECT json_group_array(event_id ORDER BY seq) FROM internal_events
 WHERE receiver_kind='ticket' AND receiver_id=? AND delivery_status IN ('pending','dispatching')
 AND kind IN (?,?)`, &pending, t.ID, ticketSessionStarted, ticketSessionUpdateKind)
	if err != nil {
		return err
	}
	for _, id := range pending {
		if err := notifyUnconfirmedExecution(ctx, tx, t, id); err != nil {
			return err
		}
	}
	return nil
}

func notifyTicketSilence(ctx context.Context, tx *sql.Tx, b *SessionBinding, t Ticket) error {
	o := b.WorkObservation
	if o.State != "ended" {
		o.ReplyState = "unconfirmed"
		return notifyUnconfirmedExecution(ctx, tx, t, o.WorkEventID)
	}
	o.ReplyState = "missing"
	return enqueueTicketNotice(ctx, tx, t, o.WorkEventID, missingReplyKind,
		"Ticket "+t.ID+" went idle after the reminder without replying. Review the work and decide whether to follow up.")
}

func notifyUnconfirmedExecution(ctx context.Context, tx *sql.Tx, t Ticket, workID string) error {
	return enqueueTicketNotice(ctx, tx, t, workID, uncertainReplyKind,
		"Core could not confirm execution for Ticket "+t.ID+". Check its Session and event history before retrying.")
}

func enqueueTicketNotice(ctx context.Context, tx *sql.Tx, t Ticket, workID, kind, message string) error {
	id := creationKey("evt", kind, workID)
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM internal_events WHERE event_id=?)`, id).Scan(&exists); err != nil || exists {
		return err
	}
	return enqueueInternalEvent(ctx, tx, internalEvent{
		ID: id, Kind: kind,
		Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "issue", IssueID: t.IssueID},
		Content: markdownText(message), Refs: []EventReference{{Kind: "ticket", ID: t.ID}, {Kind: "internal_event", ID: workID}},
	})
}

// Recheck interrupted subscriptions under the same per-binding lock as dispatch.
// A queued reminder resumes through the ordinary event queue.
func (s *Server) ticketObservationCandidates(ctx context.Context) []eventCandidate {
	rows, err := s.store.db.QueryContext(ctx, `SELECT b.id FROM session_bindings b
 JOIN tickets t ON t.id=b.owner_id AND t.body->>'$.currentSessionBindingId'=b.id
 WHERE b.role='ticket' AND b.state='ready' AND t.body->>'$.status'='active'
 AND (b.body->>'$.workObservation.replyState' IN ('waiting','reminded')
 OR (b.body->>'$.workObservation.replyState'='received' AND b.body->>'$.workObservation.observationGap'='confirmed_by_history'))
 AND b.body->>'$.workObservation.state'<>'ended'
 AND NOT EXISTS (SELECT 1 FROM internal_events WHERE receiver_kind='ticket' AND receiver_id=+b.owner_id
 AND delivery_status IN ('pending','dispatching')) ORDER BY b.seq`)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var candidates []eventCandidate
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			return nil
		}
		if _, live := s.ticketWatches.Load(id); !live {
			candidates = append(candidates, eventCandidate{id: id, role: "ticket"})
		}
	}
	return candidates
}

func (s *Server) resumeTicketObservation(life, call context.Context, b SessionBinding, spec resource.SessionSpec) {
	o := b.WorkObservation
	if o == nil || !o.matches(b) || o.State == "ended" {
		return
	}
	// A recovered reply ends reminder eligibility, but the execution can
	// still be running and needs the same end observation as a live input.
	replied := o.ReplyState == "received" && o.ObservationGap == "confirmed_by_history"
	if !o.expectsReply() && !replied {
		return
	}
	if _, live := s.ticketWatches.Load(b.ID); live {
		return
	}
	var outstanding bool
	if err := s.store.db.QueryRowContext(call, newerTicketExecution, b.OwnerID, o.ExecutionEventID).Scan(&outstanding); err != nil || outstanding {
		return
	}
	w := s.prepareTicketWatch(call, b, Attempt{ID: o.AttemptID})
	w.evidence = *o
	// Subscribe first so a transition racing GetSession remains visible.
	c, err := s.massClient()
	if err != nil {
		w.close()
		return
	}
	defer func() { _ = c.Close() }()
	var session resource.Session
	err = c.GetSession(call, bindingSessionRef(b), &session)
	if err != nil || !bindingMatches(b, spec, session) {
		w.close()
		if errorCode(err) == "not_found" || err == nil {
			if replied {
				w.evidence.loseContinuity("session_missing")
				_ = s.store.recordTicketObservation(life, b, w.evidence)
				return
			}
			b.State, b.LastError = "pending", "session_missing"
			_ = s.store.updateBinding(life, b)
		}
		return
	}
	e := &w.evidence
	e.ObservedAt, e.Continuous = now(), false
	switch session.Status.State {
	case events.Running, events.RequiresAction:
		if w.sub == nil {
			return
		}
		e.State, e.ActivityObserved = "observing", true
	case events.Idle:
		if e.ReplyState == "reminded" && !e.ActivityObserved {
			e.loseContinuity("execution_unconfirmed")
		} else {
			e.State = "ended"
			e.End = &WorkEnd{At: e.ObservedAt, Reason: "idle"}
		}
	case events.Unknown:
		e.loseContinuity("execution_unconfirmed")
	case "offline", "closing", "opening":
		if replied {
			e.loseContinuity("session_offline")
			break
		}
		w.close()
		b.State, b.LastError = "pending", "session_resume_required"
		_ = s.store.updateBinding(life, b)
		return
	default:
		w.close()
		return
	}
	err = s.store.recordTicketObservation(life, b, *e)
	s.startTicketWatch(life, b, w, err == nil)
}
