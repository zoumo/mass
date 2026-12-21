package server

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

const latestDispatch = `SELECT event_id FROM internal_events
 WHERE receiver_kind='ticket' AND receiver_id=? AND kind IN ('ticket_session_started','ticket_session_update')
 AND delivery_status IN ('sent','dispatching') AND attempts->>'$[#-1].bindingId'=?
 AND attempts->>'$[#-1].sessionId'=? AND attempts->>'$[#-1].sessionUid'=?
 AND seq>=coalesce((SELECT seq FROM internal_events WHERE event_id=?),0)
 ORDER BY seq DESC LIMIT 1`

func awaitingDispatch(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT event_id FROM (`+latestDispatch+`) current
 WHERE EXISTS (SELECT 1 FROM internal_events d WHERE d.event_id=current.event_id AND d.delivery_status='sent'
 AND NOT EXISTS (SELECT 1 FROM internal_events newer WHERE newer.receiver_kind='ticket'
 AND newer.receiver_id=d.receiver_id AND newer.kind IN ('ticket_session_started','ticket_session_update')
 AND newer.seq>d.seq AND newer.delivery_status IN ('pending','dispatching','sent'))
 AND NOT EXISTS (SELECT 1 FROM internal_events reply WHERE reply.sender_kind='ticket'
 AND reply.sender_id=d.receiver_id AND reply.kind='ticket_reply' AND reply.seq>d.seq
 AND reply.internal_info->>'$.sessionBindingId'=? AND reply.internal_info->>'$.dispatchEventId'=d.event_id))`,
		b.OwnerID, b.ID, b.SessionID, b.SessionUID, b.StartEventID, b.ID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

type ticketWatch struct {
	eventID       string
	spec          resource.SessionSpec
	sub           *client.Subscription
	mu            sync.Mutex
	timer         *time.Timer
	timerDone     chan struct{}
	timerDoneOnce *sync.Once
	gen           uint64
	closed        bool
}

func (s *Server) prepareTicketWatch(ctx context.Context, b sessionpkg.SessionBinding, spec resource.SessionSpec) *ticketWatch {
	w := &ticketWatch{spec: spec}
	setup, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if c, err := s.massClient(); err == nil {
		w.sub, err = c.SubscribeBusiness(setup, bindingSessionRef(b))
		if err != nil {
			_ = c.Close()
		}
	}
	return w
}

func (w *ticketWatch) close() {
	if w != nil {
		w.mu.Lock()
		w.closed = true
		w.gen++
		if w.timer != nil {
			w.timer.Stop()
			w.timer = nil
		}
		if w.timerDoneOnce != nil {
			w.timerDoneOnce.Do(func() { close(w.timerDone) })
			w.timerDone = nil
			w.timerDoneOnce = nil
		}
		w.mu.Unlock()
	}
	if w != nil && w.sub != nil {
		_ = w.sub.Close()
	}
}

func (w *ticketWatch) cancelTimer() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if w.timerDoneOnce != nil {
		w.timerDoneOnce.Do(func() { close(w.timerDone) })
		w.timerDone = nil
		w.timerDoneOnce = nil
	}
	w.gen++
}

func (w *ticketWatch) startTimer(delay time.Duration, callback func(uint64)) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.timer != nil || w.timerDone != nil {
		return false
	}
	gen := w.gen
	done := make(chan struct{})
	doneOnce := &sync.Once{}
	w.timerDone = done
	w.timerDoneOnce = doneOnce
	w.timer = time.AfterFunc(delay, func() {
		w.mu.Lock()
		if w.gen != gen {
			w.mu.Unlock()
			doneOnce.Do(func() { close(done) })
			w.mu.Lock()
			if w.timerDone == done {
				w.timerDone = nil
				w.timerDoneOnce = nil
			}
			w.mu.Unlock()
			return
		}
		w.timer = nil
		w.mu.Unlock()
		defer func() {
			doneOnce.Do(func() { close(done) })
			w.mu.Lock()
			if w.timerDone == done {
				w.timerDone = nil
				w.timerDoneOnce = nil
			}
			w.mu.Unlock()
		}()
		callback(gen)
	})
	return true
}

func (w *ticketWatch) waitTimer(ctx context.Context) {
	w.mu.Lock()
	done := w.timerDone
	w.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func cancelsTicketIdleTimer(event events.SessionEvent) bool {
	return event.Replay == nil && event.Type() == "session.state_update"
}

func (w *ticketWatch) withCurrent(gen uint64, callback func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.gen != gen {
		return
	}
	callback()
}

func (s *Server) stopTicketWatch(bindingID string) {
	if value, ok := s.ticketWatches.LoadAndDelete(bindingID); ok {
		value.(*ticketWatch).close()
	}
}

func (s *Server) stopTicketWatchIfCurrent(bindingID string, w *ticketWatch) {
	s.ticketWatches.CompareAndDelete(bindingID, w)
	w.close()
}

func (s *Server) startTicketWatch(life context.Context, b sessionpkg.SessionBinding, w *ticketWatch, settled bool) {
	if !settled || life.Err() != nil {
		w.close()
		return
	}
	s.ticketWatches.Store(b.ID, w)
	s.ticketWatchGroup.Go(func() {
		defer s.ticketWatches.CompareAndDelete(b.ID, w)
		defer w.close()
		for life.Err() == nil {
			if w.sub != nil && w.sub.Err() != nil {
				return
			}
			if s.checkTicketIdle(life, b, w) {
				return
			}
			if w.sub == nil {
				w.waitTimer(life)
				return
			}
			for {
				event, err := w.sub.Next(life)
				if err != nil || event.SessionID != b.SessionID || event.SessionName != b.Name || event.Namespace != b.Namespace {
					return
				}
				if cancelsTicketIdleTimer(event) {
					w.cancelTimer()
					break
				}
			}
		}
	})
}

func terminalTicketIdleEligibility(b sessionpkg.SessionBinding, spec resource.SessionSpec, session resource.Session) bool {
	return !sessionpkg.BindingMatches(b, spec, session) || session.Spec.Archived || !ownedOnlineSession(session) || session.Status.AppliedGeneration != session.Metadata.Generation
}

func (s *Server) checkTicketIdle(life context.Context, b sessionpkg.SessionBinding, w *ticketWatch) bool {
	ctx, cancel := context.WithTimeout(life, 3*time.Second)
	defer cancel()
	c, err := s.massClient()
	if err != nil {
		return true
	}
	defer func() { _ = c.Close() }()
	var session resource.Session
	err = c.GetSession(ctx, bindingSessionRef(b), &session)
	if err != nil || terminalTicketIdleEligibility(b, w.spec, session) {
		return true
	}
	if session.Status.State != events.Idle {
		w.cancelTimer()
		return false
	}
	if w.sub != nil && w.sub.Err() != nil {
		return true
	}
	delay := s.config.IdleReminderDelay
	if delay <= 0 {
		delay = defaultIdleReminderDelay
	}
	w.startTimer(delay, func(gen uint64) {
		if life.Err() != nil {
			return
		}
		checkCtx, checkCancel := context.WithTimeout(life, 3*time.Second)
		defer checkCancel()
		var current resource.Session
		massClient, getErr := s.massClient()
		if getErr != nil {
			w.close()
			return
		}
		defer func() { _ = massClient.Close() }()
		if getErr = massClient.GetSession(checkCtx, bindingSessionRef(b), &current); getErr != nil {
			w.close()
			return
		}
		if terminalTicketIdleEligibility(b, w.spec, current) {
			s.stopTicketWatchIfCurrent(b.ID, w)
			return
		}
		if current.Status.State != events.Idle || w.sub != nil && w.sub.Err() != nil {
			return
		}
		var queueErr error
		w.withCurrent(gen, func() {
			queueErr = s.store.queueIdleReminder(checkCtx, b, w.eventID)
		})
		if queueErr != nil {
			w.close()
		}
	})
	return false
}

func (s *Store) queueIdleReminder(ctx context.Context, b sessionpkg.SessionBinding, eventID string) (retErr error) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ticket, x, err := s.currentBoundTicket(ctx, tx, b)
	if errorCode(err) == "stale_binding" {
		return nil
	}
	if err != nil || ticket.Status != "active" || x.State != "ready" {
		return err
	}
	id, err := awaitingDispatch(ctx, tx, x)
	if err != nil || id == "" || id != eventID {
		return err
	}
	reminder := model.CreationKey("evt", replyReminderKind, id)
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM internal_events WHERE event_id=?)`, reminder).Scan(&exists); err != nil || exists {
		return err
	}
	if x.ReminderEventID != "" {
		if err := supersedeInternalEvent(ctx, tx, x.ReminderEventID); err != nil {
			return err
		}
	}
	x.ReminderEventID = reminder
	var links []trace.Link
	if s.telemetry.tracesEnabled {
		links = bindingCreation.links(ctx, tx, nil, x.ID, 0)
	}
	enqueueCtx, finish := s.telemetry.startOperation(ctx, "reply.reminder", b.Role, trace.WithLinks(links...))
	defer func() { finish(operationOutcome(retErr, "queued")) }()
	if err := enqueueReplyReminder(enqueueCtx, tx, &x, ticket); err != nil {
		return err
	}
	if err := saveBindingBody(ctx, tx, x); err != nil {
		return err
	}
	return tx.Commit()
}

func enqueueReplyReminder(ctx context.Context, tx *sql.Tx, x *sessionpkg.SessionBinding, ticket ticketpkg.Ticket) error {
	return enqueueInternalEvent(ctx, tx, internalEvent{
		ID: x.ReminderEventID, Kind: replyReminderKind, Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "ticket", TicketID: ticket.ID},
		Content: ticketpkg.Markdown("Your session appears to have gone idle, and Core has not received a reply for the current request. Please use `reply_issue` to share your progress, results, or any help you need. If a previous reply attempt failed, try submitting it again. Summarize what you have already done without repeating the work."),
	})
}

func (s *Store) notifyUnavailableTicket(ctx context.Context, tx *sql.Tx, b *sessionpkg.SessionBinding) error {
	t, err := s.ticketForBinding(ctx, tx, *b)
	if err != nil || t.Status != "active" {
		return err
	}
	id, err := awaitingDispatch(ctx, tx, *b)
	if err != nil {
		return err
	}
	if id != "" {
		if err := notifyUnconfirmedExecution(ctx, tx, t, id); err != nil {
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

func notifyUnconfirmedExecution(ctx context.Context, tx *sql.Tx, t ticketpkg.Ticket, dispatchID string) error {
	return enqueueTicketNotice(ctx, tx, t, dispatchID, uncertainReplyKind,
		"Core could not confirm execution for Ticket "+t.ID+". Check its Session and event history before retrying.")
}

func enqueueTicketNotice(ctx context.Context, tx *sql.Tx, t ticketpkg.Ticket, dispatchID, kind, message string) error {
	id := model.CreationKey("evt", kind, dispatchID)
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM internal_events WHERE event_id=?)`, id).Scan(&exists); err != nil || exists {
		return err
	}
	return enqueueInternalEvent(ctx, tx, internalEvent{
		ID: id, Kind: kind,
		Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "issue", IssueID: t.IssueID},
		Content: ticketpkg.Markdown(message), Refs: []ticketpkg.EventReference{{Kind: "ticket", ID: t.ID}, {Kind: "internal_event", ID: dispatchID}},
	})
}

// Recheck interrupted subscriptions under the same per-binding lock as dispatch.
// A queued reminder resumes through the ordinary event queue.
func (s *Server) ticketObservationCandidates(ctx context.Context) []eventCandidate {
	rows, err := s.store.database().QueryContext(ctx, `SELECT b.id FROM session_bindings b
 JOIN tickets t ON t.id=b.owner_id AND b.retired_at IS NULL
 WHERE b.role='ticket' AND b.state='ready' AND t.body->>'$.status'='active'
 AND b.body->>'$.reminderEventId' IS NULL
 AND EXISTS (SELECT 1 FROM internal_events d WHERE d.seq=(SELECT max(request.seq) FROM internal_events request
 WHERE request.receiver_kind='ticket' AND request.receiver_id=b.owner_id
 AND request.kind IN ('ticket_session_started','ticket_session_update') AND request.delivery_status='sent')
 AND d.attempts->>'$[#-1].bindingId'=b.id AND NOT EXISTS (SELECT 1 FROM internal_events reply
 WHERE reply.sender_kind='ticket' AND reply.sender_id=b.owner_id AND reply.kind='ticket_reply'
 AND reply.internal_info->>'$.sessionBindingId'=b.id AND reply.internal_info->>'$.dispatchEventId'=d.event_id))
 AND NOT EXISTS (SELECT 1 FROM internal_events WHERE receiver_kind='ticket' AND receiver_id=b.owner_id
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

func (s *Server) resumeTicketObservation(life, call context.Context, b sessionpkg.SessionBinding, spec resource.SessionSpec) {
	if _, live := s.ticketWatches.Load(b.ID); live {
		return
	}
	tx, err := s.store.beginTx(call, nil)
	if err != nil {
		return
	}
	id, err := awaitingDispatch(call, tx, b)
	_ = tx.Rollback()
	if err != nil || id == "" || b.ReminderEventID == model.CreationKey("evt", replyReminderKind, id) {
		return
	}
	w := s.prepareTicketWatch(call, b, spec)
	w.eventID = id
	s.startTicketWatch(life, b, w, true)
}
