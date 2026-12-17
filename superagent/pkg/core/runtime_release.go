package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	goruntime "runtime"
	"time"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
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

// Closing a shared app-server attachment alone cannot fence an active writer.
// Follow skipped generations to the last worker on this exact Session.
func (s *Store) ticketWriterReleased(ctx context.Context, b SessionBinding) bool {
	if b.PreviousOwnerUnknown {
		return false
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
	if o == nil || !o.matches(b) || !o.Continuous || o.State != "ended" || o.End == nil || o.End.EventID == "" {
		return false
	}
	// A later attempt may have reached the writer before Core lost its reply.
	var unsettled bool
	err := s.db.QueryRowContext(ctx, unsettledTicketExecution, b.OwnerID).Scan(&unsettled)
	return err == nil && !unsettled
}

func canReplaceAfterTimeout(b SessionBinding, session resource.Session, err error) bool {
	if b.PreviousOwnerUnknown ||
		session.Status.State != "offline" || session.Status.Reason != resource.SessionReasonOwnerReleased ||
		session.Metadata.ResourceVersion == "" || !recoveryExpired(b.Recovery) {
		return false
	}
	op, ok := errors.AsType[*runtime.OperationError](err)
	if !ok || op.Code != "conflict" {
		return false
	}
	switch op.Reason {
	case runtime.ResumeReasonCapacity, runtime.ResumeReasonRuntimeUnavailable:
		return true
	}
	return false
}

func recoveryExpired(r *Recovery) bool {
	return r.CreatedAt <= after(-12*time.Second)
}
