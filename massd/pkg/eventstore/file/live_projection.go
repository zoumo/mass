package file

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
)

const (
	projectBatchRecords = 64
	projectBatchBytes   = 2 << 20
	projectRetry        = 25 * time.Millisecond
	projectDrainTimeout = time.Second
	projectRebuildWALs  = 8
)

var errProjectionDeferred = errors.New("projection deferred")

type projectionRow struct {
	position uint64
	id       string
	kind     string
	item     string
	payload  []byte
	private  bool
}

// Only the projection loop tracks slots. A slot covers both an in-flight
// open and the retained WAL used to catch up across multiple SQL batches.
type projectionRebuild struct {
	slots   map[*historySession]*rebuildOpen
	openWAL func(*historySession) error
	workers sync.WaitGroup
}

type rebuildOpen struct {
	// Both fields are protected by the Session lock.
	done bool
	err  error
}

// ProjectionStatus reports in-process SQLite catch-up without reading WAL
// payloads or waiting for a SQLite lock.
type ProjectionStatus struct {
	PendingRecords uint64
	PendingBytes   int64
	Frozen         bool
	LastError      error
}

func (s *Store) ProjectionStatus(id string) (ProjectionStatus, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	if err := s.usable(true); err != nil {
		return ProjectionStatus{}, err
	}
	if err := resource.ValidateSessionID(id); err != nil {
		return ProjectionStatus{}, err
	}
	session := s.session(id)
	if session == nil {
		return ProjectionStatus{}, nil
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	session.projectionMu.Lock()
	defer session.projectionMu.Unlock()
	return ProjectionStatus{
		PendingRecords: session.end.index - session.projected,
		PendingBytes:   session.backlog,
		Frozen:         session.frozen || session.syncErr != nil,
		LastError:      errors.Join(session.syncErr, session.projectionErr),
	}, nil
}

func (s *Store) startWorker(openWAL func(*historySession) error) {
	s.wake = make(chan struct{}, 1)
	s.stop = make(chan struct{})
	s.projected = make(chan error, 1)
	s.flushStop = make(chan struct{})
	s.flushed = make(chan error, 1)
	go s.runHistoryFlush()
	go func() { s.projected <- s.runProjection(openWAL) }()
}

func (s *Store) runProjection(openWAL func(*historySession) error) error {
	var draining bool
	var deadline time.Time
	rebuild := &projectionRebuild{
		slots: make(map[*historySession]*rebuildOpen, projectRebuildWALs), openWAL: openWAL,
	}
	// Close must wait for in-flight opens, including after a drain error.
	defer rebuild.workers.Wait()
	for {
		select {
		case <-s.stop:
			if !draining {
				deadline = time.Now().Add(projectDrainTimeout)
				draining = true
			}
		default:
		}
		didWork, deferred, err := s.projectRound(rebuild)
		if draining {
			if !didWork && (!deferred && err == nil || err != nil && time.Now().After(deadline)) {
				return err
			}
			if !didWork {
				time.Sleep(projectRetry)
			}
			continue
		}
		if didWork {
			continue
		}
		var retryAt <-chan time.Time
		if deferred || err != nil {
			retryAt = time.After(projectRetry)
		}
		select {
		case <-s.stop:
		case <-s.wake:
		case <-retryAt:
		}
	}
}

func (s *Store) projectRound(rebuild *projectionRebuild) (progressed, deferred bool, result error) {
	for session, open := range rebuild.slots {
		if session.mu.TryLock() {
			if session.discarding && open.done {
				delete(rebuild.slots, session)
			}
			session.mu.Unlock()
		}
	}
	for _, session := range s.sessionList() {
		ok, err := s.projectSession(session, rebuild)
		if errors.Is(err, errProjectionDeferred) {
			deferred = true
			continue
		}
		if err != nil {
			// A failed cold projection must not reserve a slot that the
			// next Session can use. Its entire WAL is already durable.
			if rebuild.slots[session] != nil && session.mu.TryLock() {
				err = errors.Join(err, rebuild.release(session))
				session.mu.Unlock()
			}
		}
		session.projectionMu.Lock()
		session.projectionErr = err
		session.projectionMu.Unlock()
		progressed = progressed || ok
		if err != nil {
			result = errors.Join(result, fmt.Errorf("project Session %s: %w", session.identity.SessionID, err))
		}
	}
	return progressed, deferred, result
}

func (s *Store) projectSession(session *historySession, rebuild *projectionRebuild) (bool, error) {
	start, generation, rows, err := s.readProjectionBatch(session, rebuild)
	if err != nil || len(rows) == 0 {
		return false, err
	}
	n, err := s.commitProjection(session, generation, start, rows)
	if n != 0 {
		session.projectionMu.Lock()
		session.projected = rows[n-1].position
		for _, row := range rows[:n] {
			session.backlog -= int64(len(row.payload))
		}
		session.projectionMu.Unlock()
	}
	return n != 0, err
}

func (s *Store) readProjectionBatch(session *historySession, rebuild *projectionRebuild) (uint64, uint64, []projectionRow, error) {
	if !session.mu.TryLock() {
		return 0, 0, nil, errProjectionDeferred
	}
	defer session.mu.Unlock()
	if session.discarding {
		return 0, 0, nil, nil
	}
	open := rebuild.slots[session]
	if open != nil {
		if !open.done {
			return 0, 0, nil, errProjectionDeferred
		}
		if open.err != nil {
			delete(rebuild.slots, session)
			return 0, 0, nil, open.err
		}
	}
	if session.frozen {
		return 0, 0, nil, errors.New("WAL append outcome unresolved")
	}
	session.projectionMu.Lock()
	start := session.projected
	session.projectionMu.Unlock()
	end := session.durable.index
	if open != nil && (!session.lastUse.IsZero() || start == end) {
		if err := rebuild.release(session); err != nil {
			return 0, 0, nil, err
		}
	}
	if start == end {
		return 0, 0, nil, nil
	}
	if session.log == nil {
		if len(rebuild.slots) < projectRebuildWALs {
			rebuild.start(session, s.notifyProjection)
		}
		return 0, 0, nil, errProjectionDeferred
	}

	var rows []projectionRow
	var size int
	for position := start + 1; position <= end && len(rows) < projectBatchRecords; position++ {
		event, raw, err := session.log.read(position)
		if err != nil {
			return 0, 0, nil, err
		}
		if len(rows) > 0 && size+len(raw) > projectBatchBytes {
			break
		}
		rows = append(rows, projectionRow{position: position, id: event.EventID, kind: event.Type(), item: event.ItemID, payload: raw, private: event.Private()})
		size += len(raw)
	}
	return start, session.generation, rows, nil
}

func (r *projectionRebuild) start(session *historySession, wake func()) {
	open := &rebuildOpen{}
	r.slots[session] = open
	r.workers.Go(func() {
		session.mu.Lock()
		if !session.discarding {
			open.err = r.openWAL(session)
		}
		open.done = true
		session.mu.Unlock()
		wake()
	})
}

// release requires the Session lock. A live append or committed
// read takes ownership of the shared handle and releases the rebuild slot.
func (r *projectionRebuild) release(session *historySession) error {
	var err error
	if session.lastUse.IsZero() {
		err = session.closeWAL()
		if session.log != nil {
			return err
		}
	}
	delete(r.slots, session)
	return err
}

func (s *Store) commitProjection(session *historySession, generation, start uint64, rows []projectionRow) (int, error) {
	ctx := context.Background()
	tx, err := s.sql.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	session.projectionMu.Lock()
	discarding := session.discarding
	session.projectionMu.Unlock()
	if discarding {
		return 0, nil
	}
	id := session.identity.SessionID
	last := rows[len(rows)-1]
	eventID, current, err := historyProgress(tx, id)
	if err != nil {
		return 0, err
	}
	if current > start && current <= last.position {
		// A failed commit may have settled a prefix of this attempt. A later
		// Append can extend this attempt beyond the original batch end.
		n := int(current - start)
		if eventID == nil || *eventID != rows[n-1].id {
			return 0, errProjectionMismatch
		}
		if err := verifyProjectedBatch(ctx, tx, id, rows[:n]); err != nil {
			return 0, err
		}
		return n, nil
	}
	if current != start {
		return 0, fmt.Errorf("%w: unexpected checkpoint %d, want %d", errProjectionMismatch, current, start)
	}
	var triggers int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='trigger'").Scan(&triggers); err != nil {
		return 0, err
	}
	if triggers != 0 {
		return 0, fmt.Errorf("%w: unexpected projection triggers", errProjectionMismatch)
	}
	for _, row := range rows {
		if row.private {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO event VALUES(?,?,?,?,?,?,?)
			ON CONFLICT(session_id,type,item_id) DO UPDATE SET
			event_id=excluded.event_id,payload=excluded.payload,latest_position=excluded.latest_position`,
			id, row.position, row.id, row.kind, row.item, row.payload, row.position); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sync_progress VALUES(?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET event_id=excluded.event_id,position=excluded.position`,
		id, last.id, last.position); err != nil {
		return 0, err
	}
	// The authorization point permits an in-flight commit to settle the
	// already confirmed prefix, but precludes work from an old generation.
	// Never hold the append lock across SQLite Commit, which can block.
	session.projectionMu.Lock()
	valid := !session.discarding && !session.frozen && session.generation == generation
	session.projectionMu.Unlock()
	if !valid {
		return 0, nil
	}
	if err := s.projectCommit(tx); err != nil {
		return 0, err
	}
	return len(rows), nil
}

func verifyProjectedBatch(ctx context.Context, tx *sql.Tx, id string, rows []projectionRow) error {
	type key struct{ kind, item string }
	latest := make(map[key]projectionRow)
	for _, row := range rows {
		if row.private {
			continue
		}
		latest[key{row.kind, row.item}] = row
	}
	for _, row := range latest {
		var matches int
		if err := tx.QueryRowContext(ctx,
			"SELECT count(*) FROM event WHERE session_id=? AND latest_position=? AND event_id=? AND type=? AND item_id=? AND payload=?",
			id, row.position, row.id, row.kind, row.item, row.payload).Scan(&matches); err != nil {
			return err
		}
		if matches != 1 {
			return errProjectionMismatch
		}
	}
	return nil
}
