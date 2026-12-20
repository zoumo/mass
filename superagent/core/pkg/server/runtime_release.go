package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"database/sql"
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type runtimeReleaseCandidate struct {
	binding sessionpkg.SessionBinding
	spec    resource.SessionSpec
}

func (s *Store) runtimeReleaseCandidates(ctx context.Context, targetID, runtimeUID, runtimeVersion string) []runtimeReleaseCandidate {
	rows, err := s.database().QueryContext(ctx, `SELECT body,spec FROM session_bindings WHERE state='dormant' AND id<>?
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
func (s *Server) observeRuntimeReleases(ctx context.Context, c *client.Client, rt resource.Runtime, targetID string) []sessionpkg.RuntimeBindingRelease {
	candidates := s.store.runtimeReleaseCandidates(ctx, targetID, rt.Metadata.UID, rt.Metadata.ResourceVersion)
	var releases []sessionpkg.RuntimeBindingRelease
	for _, entry := range candidates {
		b := entry.binding
		var session resource.Session
		if b.SessionUID == "" || b.SessionID == "" || c.GetSession(ctx, bindingSessionRef(b), &session) != nil ||
			session.Status.State != "offline" || !sessionpkg.BindingMatches(b, entry.spec, session) {
			continue
		}
		releases = append(releases, sessionpkg.RuntimeBindingRelease{
			SessionBindingID: b.ID, SessionID: b.SessionID, SessionUID: b.SessionUID,
			Close: sessionpkg.BindingClose{At: model.Now(), ResourceVersion: session.Metadata.ResourceVersion, Method: "runtime_stopped"},
		})
	}
	return releases
}

func saveRelatedReleases(ctx context.Context, tx *sql.Tx, releases []sessionpkg.RuntimeBindingRelease) error {
	for _, release := range releases {
		raw, err := json.Marshal(release.Close)
		if err != nil {
			return storageError()
		}
		_, err = tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.close',json(?))
 WHERE id=? AND state='dormant' AND json_type(body,'$.close') IS NULL
 AND json_extract(body,'$.sessionId')=? AND json_extract(body,'$.sessionUid')=?`,
			raw, release.SessionBindingID, release.SessionID, release.SessionUID)
		if err != nil {
			return storageError()
		}
	}
	return nil
}

func (s *Store) writerReleased(ctx context.Context, b sessionpkg.SessionBinding) bool {
	return writerReleased(ctx, s.database(), b)
}

func writerReleased(ctx context.Context, query recoveryReader, b sessionpkg.SessionBinding) bool {
	if b.PreviousOwnerUnknown || b.SessionID == "" || b.SessionUID == "" {
		return false
	}
	if b.Role == "issue" && b.HandoffPending && b.Close == nil {
		if b.Stop == nil || b.Stop.Status != "observed" || sessionpkg.RequiresRuntimeStop(b) {
			return false
		}
		unsettled, err := hasUnsettledBindingInput(ctx, query, b)
		return err == nil && !unsettled
	}
	if b.Role != "ticket" {
		return true
	}
	// A confirmed Runtime stop also isolates a shared writer. In both cases
	// every prior write must have a settled outcome.
	if sessionpkg.RequiresRuntimeStop(b) {
		if b.Close == nil || b.Close.Method != "runtime_stopped" || b.Close.ResourceVersion == "" {
			return false
		}
	}
	return ticketWritesSettled(ctx, query, b.OwnerID)
}

func ticketWritesSettled(ctx context.Context, query recoveryReader, ticketID string) bool {
	if ticketID == "" {
		return false
	}
	var blocked bool
	err := query.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM internal_events e LEFT JOIN json_each(e.attempts) a ON true
 WHERE e.receiver_kind='ticket' AND e.receiver_id=? AND e.kind<>'context_supplement'
 AND (e.delivery_status='dispatching' OR (a.value IS NOT NULL AND a.value->>'$.confirmedBy' IS NOT 'history'
 AND (coalesce(a.value->>'$.outcome','')='' OR a.value->>'$.outcome' IN ('transport_unknown','blocked_unknown') OR
 (a.value->>'$.outcome'='blocked' AND coalesce(a.value->>'$.observationGap','')<>''))))
 )`, ticketID).Scan(&blocked)
	return err == nil && !blocked
}
