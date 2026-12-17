package core

import (
	"context"
	"database/sql"
	"encoding/json"
	goruntime "runtime"
	"time"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type RuntimeBindingRelease struct {
	SessionBindingID string       `json:"sessionBindingId"`
	SessionID        string       `json:"sessionId"`
	SessionUID       string       `json:"sessionUid"`
	Close            BindingClose `json:"close"`
}

type runtimeReleaseCandidate struct {
	binding SessionBinding
	spec    resource.SessionSpec
}

func (s *Store) runtimeReleaseCandidates(ctx context.Context, targetID, runtimeUID, runtimeVersion string) []runtimeReleaseCandidate {
	rows, err := s.db.QueryContext(ctx, `SELECT body,spec FROM session_bindings WHERE state='revoked' AND id<>?
 AND json_extract(body,'$.runtimeUid')=? AND json_extract(body,'$.runtimeResourceVersion')=?
 AND json_type(body,'$.close') IS NULL AND NOT COALESCE(json_extract(body,'$.previousOwnerUnknown'),0)`,
		targetID, runtimeUID, runtimeVersion)
	if err != nil {
		return nil
	}
	var candidates []runtimeReleaseCandidate
	for rows.Next() {
		var entry runtimeReleaseCandidate
		var b, spec []byte
		if rows.Scan(&b, &spec) != nil || json.Unmarshal(b, &entry.binding) != nil ||
			json.Unmarshal(spec, &entry.spec) != nil {
			_ = rows.Close()
			return nil
		}
		candidates = append(candidates, entry)
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil || closeErr != nil {
		return nil
	}
	return candidates
}

// A shared Runtime stop can account for another retired binding only if Core
// recorded the same Runtime instance and massd verifies that binding offline.
func (s *Server) observeRuntimeReleases(ctx context.Context, c *client.Client, rt resource.Runtime, targetID string) []RuntimeBindingRelease {
	candidates := s.store.runtimeReleaseCandidates(ctx, targetID, rt.Metadata.UID, rt.Metadata.ResourceVersion)
	var releases []RuntimeBindingRelease
	for _, entry := range candidates {
		b := entry.binding
		var session resource.Session
		if b.SessionUID == "" || b.SessionID == "" || c.GetSession(ctx, bindingSessionRef(b), &session) != nil ||
			session.Status.State != "offline" || !bindingMatches(b, entry.spec, session) {
			continue
		}
		releases = append(releases, RuntimeBindingRelease{
			SessionBindingID: b.ID, SessionID: b.SessionID, SessionUID: b.SessionUID,
			Close: BindingClose{At: now(), ResourceVersion: session.Metadata.ResourceVersion, Method: "runtime_stopped"},
		})
	}
	return releases
}

func saveRelatedReleases(ctx context.Context, tx *sql.Tx, releases []RuntimeBindingRelease) error {
	for _, release := range releases {
		raw, err := json.Marshal(release.Close)
		if err != nil {
			return storageError()
		}
		_, err = tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.close',json(?))
 WHERE id=? AND state='revoked' AND json_type(body,'$.close') IS NULL
 AND json_extract(body,'$.sessionId')=? AND json_extract(body,'$.sessionUid')=?`,
			raw, release.SessionBindingID, release.SessionID, release.SessionUID)
		if err != nil {
			return storageError()
		}
	}
	return nil
}

// Chat can start or resume work without an internal event. Fence existing
// attempts, including ones awaiting a receipt, before sending the RPC.
// A late observation can still settle a reply, but cannot prove release.
// New attempts get their own evidence, even on a reused Session.
func fenceTicketWriter(ctx context.Context, tx *sql.Tx, b SessionBinding) error {
	_, err := tx.ExecContext(ctx, `UPDATE internal_events
 SET attempts=json_set(attempts,'$[#-1].interleavedChat',json('true'))
 WHERE receiver_kind='ticket' AND receiver_id=? AND kind<>'context_supplement'
 AND attempts->>'$[#-1].sessionId'=? AND attempts->>'$[#-1].sessionUid'=?
 AND attempts->>'$[#-1].interleavedChat' IS NULL`, b.OwnerID, b.SessionID, b.SessionUID)
	return err
}

// Closing a shared app-server attachment alone cannot fence an active writer.
// Follow skipped generations to the last worker on this exact Session.
func (s *Store) writerReleased(ctx context.Context, b SessionBinding) bool {
	if b.PreviousOwnerUnknown {
		return false
	}
	if b.Role != "ticket" {
		// Router and Issue authority is fenced by the binding transaction.
		return true
	}
	if b.RuntimeType == "claude" && (goruntime.GOOS == "darwin" || goruntime.GOOS == "linux") {
		return true
	}
	for b.WorkObservation == nil && b.ReusedSession {
		old, _, _, err := s.bindingCredentials(ctx, b.PreviousSessionBindingID)
		if err != nil || old.State != "revoked" || old.Role != "ticket" || old.OwnerID != b.OwnerID ||
			old.SessionUID != b.SessionUID || old.SessionID != b.SessionID || old.Generation >= b.Generation || old.PreviousOwnerUnknown {
			return false
		}
		b = old
	}
	o := b.WorkObservation
	if o == nil || !o.matches(b) || !o.Continuous || o.State != "ended" || o.End == nil || o.End.EventID == "" ||
		o.AttemptID == "" || o.ExecutionEventID == "" {
		return false
	}
	// A later attempt may have reached the writer before Core lost its reply.
	var unsettled bool
	err := s.db.QueryRowContext(ctx, unsettledTicketExecution, b.OwnerID).Scan(&unsettled)
	if err != nil || unsettled {
		return false
	}

	// Retirement supersedes events, but cannot retract an admitted input.
	// Inspect every attempt on this Session, including skipped generations.
	// As in dispatch, the last work event in a batch owns its observation.
	rows, err := s.db.QueryContext(ctx, `SELECT e.event_id, a.value->>'$.bindingId', a.value->>'$.id',
 coalesce(a.value->>'$.outcome',''), coalesce(a.value->>'$.observationGap',''), coalesce(a.value->>'$.confirmedBy',''),
 coalesce(a.value->>'$.interleavedChat',0)
 FROM internal_events e, json_each(e.attempts) a
 WHERE e.receiver_kind='ticket' AND e.receiver_id=? AND e.kind<>'context_supplement'
 AND a.value->>'$.sessionId'=? AND a.value->>'$.sessionUid'=?
 ORDER BY e.seq DESC, a.key DESC`, b.OwnerID, b.SessionID, b.SessionUID)
	if err != nil {
		return false
	}
	defer func() { _ = rows.Close() }()
	ended := false
	for rows.Next() {
		var eventID, bindingID, attemptID, outcome, gap, confirmedBy string
		var interleavedChat bool
		if rows.Scan(&eventID, &bindingID, &attemptID, &outcome, &gap, &confirmedBy, &interleavedChat) != nil {
			return false
		}
		if confirmedBy != "history" {
			switch deliveryStatus(outcome, gap) {
			case "pending":
				continue
			case "dispatching":
				// Even an earlier lost receipt can still represent live work.
				return false
			}
		}
		if !ended {
			if interleavedChat || bindingID != b.ID || eventID != o.ExecutionEventID || attemptID != o.AttemptID || outcome != "delivered" {
				return false
			}
			ended = true
		}
	}
	return rows.Err() == nil && ended
}

func canReplaceAfterTimeout(b SessionBinding, session resource.Session) bool {
	return session.Status.State == "offline" && session.Status.Reason == resource.SessionReasonOwnerReleased &&
		session.Metadata.ResourceVersion != "" && b.Recovery.Resume.Classification == "temporarily_unavailable" &&
		recoveryExpired(b.Recovery)
}

func recoveryExpired(r *Recovery) bool {
	return r.CreatedAt <= after(-12*time.Second)
}
