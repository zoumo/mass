package server

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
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

func writerReleased(b sessionpkg.SessionBinding) bool {
	if b.PreviousOwnerUnknown || b.SessionID == "" || b.SessionUID == "" {
		return false
	}
	if b.Role == "issue" && b.HandoffPending && b.Close == nil {
		return b.Stop != nil && b.Stop.Status == "observed" && !sessionpkg.RequiresRuntimeStop(b)
	}
	if b.Role != "ticket" {
		return true
	}
	if sessionpkg.RequiresRuntimeStop(b) {
		return b.Close != nil && b.Close.Method == "runtime_stopped" && b.Close.ResourceVersion != ""
	}
	return true
}

func canReplaceAfterWeakRelease(b sessionpkg.SessionBinding) bool {
	if !writerReleased(b) {
		return false
	}
	return (b.Role != "ticket" && b.Role != "issue") ||
		b.Close != nil && b.Close.Method == "runtime_stopped" && b.Close.ResourceVersion != ""
}
