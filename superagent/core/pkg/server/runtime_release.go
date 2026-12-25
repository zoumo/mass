package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const (
	nativeSessionIsolated = "native_session_isolated"
	stoppedRuntimeUID     = "runtime_stopped_uid:"
	isolationUnconfirmed  = "session_writer_isolation_unconfirmed"
)

func participantReplacement(role string) bool {
	return role == "issue" || role == "ticket"
}

func localRuntimeConfig(rt resource.Runtime) bool {
	if rt.Spec.Type != "codex" && rt.Spec.Type != "claude" || rt.Spec.Config == nil {
		return false
	}
	launch, ok := rt.Spec.Config["launch"].(map[string]any)
	return len(rt.Spec.Config) == 0 || len(rt.Spec.Config) == 1 && ok && launch != nil
}

func matchesRuntimeOrigin(b sessionpkg.SessionBinding, uid string, generation uint64) bool {
	return b.RuntimeUID != "" && b.RuntimeUID == uid && generation != 0 &&
		(b.RuntimeGeneration == generation || b.RuntimeGeneration == 0 && generation == 1)
}

func boundLocalRuntime(b sessionpkg.SessionBinding, rt resource.Runtime) bool {
	return matchesRuntimeOrigin(b, rt.Metadata.UID, rt.Metadata.Generation) && localRuntimeConfig(rt)
}

func appliedLocalRuntime(b sessionpkg.SessionBinding, observed resource.Session, rt resource.Runtime) bool {
	return rt.Metadata.UID != "" &&
		(b.RuntimeUID == "" && b.RuntimeGeneration == 0 || matchesRuntimeOrigin(b, rt.Metadata.UID, rt.Metadata.Generation)) &&
		observed.Status.RuntimeGeneration != 0 && observed.Status.RuntimeGeneration == rt.Status.AppliedGeneration &&
		rt.Status.AppliedGeneration == rt.Metadata.Generation && localRuntimeConfig(rt)
}

func routerReplacementLocal(ctx context.Context, c *client.Client, b sessionpkg.SessionBinding) bool {
	var rt resource.Runtime
	if c.GetRuntime(ctx, b.RuntimeRef, &rt) != nil {
		return false
	}
	return boundLocalRuntime(b, rt) ||
		b.RuntimeUID == "" && b.RuntimeGeneration == 0 && rt.Metadata.Generation == 1 &&
			rt.Metadata.UID != "" && localRuntimeConfig(rt)
}

func verifiedIsolation(b sessionpkg.SessionBinding, observed resource.Session, rt resource.Runtime) bool {
	release := b.Close
	if release == nil || release.ResourceVersion == "" || release.ResourceVersion != sessionpkg.OfflineSessionVersion(observed) ||
		!boundLocalRuntime(b, rt) {
		return false
	}
	switch release.Method {
	case nativeSessionIsolated:
		return rt.Spec.Type == "claude"
	case "native_session_closed":
		return !participantReplacement(b.Role) && rt.Spec.Type == "claude"
	case "runtime_stopped", stoppedRuntimeUID + rt.Metadata.UID:
		return true
	default:
		return false
	}
}

func isolationMethod(method string) bool {
	return method == nativeSessionIsolated ||
		method == "runtime_stopped" || strings.HasPrefix(method, stoppedRuntimeUID)
}

func (s *Server) isolateReplacement(ctx, call context.Context, c *client.Client, b sessionpkg.SessionBinding, spec resource.SessionSpec, observed resource.Session) (*sessionpkg.BindingClose, error) {
	unconfirmed := model.Problem("conflict", isolationUnconfirmed)
	if b.SessionUID == "" || observed.Metadata.ResourceVersion == "" || !sessionpkg.BindingMatches(b, spec, observed) {
		return nil, unconfirmed
	}
	var targetRuntime resource.Runtime
	if err := c.GetRuntime(call, b.RuntimeRef, &targetRuntime); err != nil {
		return nil, unconfirmed
	}
	if b.RuntimeUID == "" || targetRuntime.Metadata.UID != b.RuntimeUID {
		return nil, unconfirmed
	}
	settled := !b.PreviousOwnerUnknown && verifiedIsolation(b, observed, targetRuntime)
	released := observed.Status.State == "offline" &&
		(observed.Status.Reason == resource.SessionReasonOwnerReleased || sessionpkg.ResumeRecoveryMissing(observed))
	stopped := !b.PreviousOwnerUnknown && b.RuntimeVersion != "" && boundLocalRuntime(b, targetRuntime) &&
		targetRuntime.Status.State == "stopped" && released
	localClaude := !b.PreviousOwnerUnknown && !sessionpkg.RequiresRuntimeStop(b) &&
		targetRuntime.Spec.Type == "claude" && targetRuntime.Status.State == "running"
	localRelease := localClaude && released && boundLocalRuntime(b, targetRuntime) && b.RuntimeVersion != "" &&
		b.RuntimeVersion == targetRuntime.Metadata.ResourceVersion &&
		targetRuntime.Metadata.Generation == targetRuntime.Status.AppliedGeneration
	closeable := localClaude && appliedLocalRuntime(b, observed, targetRuntime) &&
		observed.Status.State == "idle" && observed.Status.AppliedGeneration == observed.Metadata.Generation
	if !settled && !stopped && !localRelease && !closeable {
		return nil, unconfirmed
	}
	claimed, err := s.store.claimReplacement(ctx, b)
	if err != nil {
		return nil, err
	}
	var current resource.Session
	if err := c.GetSession(call, resource.SessionRef{SessionID: observed.Status.SessionID}, &current); err != nil ||
		current.Metadata.ResourceVersion != observed.Metadata.ResourceVersion || current.Status.State != observed.Status.State ||
		!sessionpkg.BindingMatches(b, spec, current) {
		s.store.releaseReplacementClaim(ctx, claimed)
		return nil, unconfirmed
	}
	var runtimeNow resource.Runtime
	if err := c.GetRuntime(call, b.RuntimeRef, &runtimeNow); err != nil || runtimeNow.Metadata.UID != targetRuntime.Metadata.UID ||
		runtimeNow.Metadata.ResourceVersion != targetRuntime.Metadata.ResourceVersion || runtimeNow.Status.State != targetRuntime.Status.State {
		s.store.releaseReplacementClaim(ctx, claimed)
		return nil, unconfirmed
	}
	if settled {
		return b.Close, nil
	}
	if stopped {
		return &sessionpkg.BindingClose{At: model.Now(), ResourceVersion: current.Metadata.ResourceVersion, Method: stoppedRuntimeUID + runtimeNow.Metadata.UID}, nil
	}
	if localRelease {
		return &sessionpkg.BindingClose{At: model.Now(), ResourceVersion: current.Metadata.ResourceVersion, Method: nativeSessionIsolated}, nil
	}
	release, err := closeOwnedWriter(call, c, b, spec, current)
	if err != nil {
		var after resource.Session
		if c.GetSession(call, resource.SessionRef{SessionID: observed.Status.SessionID}, &after) == nil &&
			after.Metadata.ResourceVersion == observed.Metadata.ResourceVersion && sessionOwnsClose(after) {
			s.store.releaseReplacementClaim(ctx, claimed)
		}
		return nil, err
	}
	return release, nil
}

func closeOwnedWriter(ctx context.Context, c *client.Client, b sessionpkg.SessionBinding, spec resource.SessionSpec, observed resource.Session) (*sessionpkg.BindingClose, error) {
	unconfirmed := model.Problem("conflict", isolationUnconfirmed)
	if !sessionOwnsClose(observed) || observed.Metadata.ResourceVersion == "" || !sessionpkg.BindingMatches(b, spec, observed) {
		return nil, unconfirmed
	}
	ref := resource.SessionRef{SessionID: observed.Status.SessionID}
	var closed resource.Session
	if err := c.CloseSessionWithPrecondition(ctx, ref, observed.Metadata.ResourceVersion, &closed); err != nil ||
		!sessionpkg.BindingMatches(b, spec, closed) || sessionpkg.OfflineSessionVersion(closed) == "" ||
		closed.Metadata.ResourceVersion == observed.Metadata.ResourceVersion || closed.Status.Reason != resource.SessionReasonOwnerReleased {
		return nil, unconfirmed
	}
	var readback resource.Session
	read, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := c.GetSession(read, ref, &readback); err != nil || !sessionpkg.BindingMatches(b, spec, readback) ||
		sessionpkg.OfflineSessionVersion(readback) != closed.Metadata.ResourceVersion || readback.Metadata.Generation != observed.Metadata.Generation {
		return nil, unconfirmed
	}
	return &sessionpkg.BindingClose{At: model.Now(), ResourceVersion: readback.Metadata.ResourceVersion, Method: nativeSessionIsolated}, nil
}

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
		if !boundLocalRuntime(b, rt) || b.SessionUID == "" || b.SessionID == "" || c.GetSession(ctx, bindingSessionRef(b), &session) != nil ||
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
	return !sessionpkg.RequiresRuntimeStop(b) || b.Close != nil && b.Close.ResourceVersion != "" &&
		(b.Close.Method == "runtime_stopped" || strings.HasPrefix(b.Close.Method, stoppedRuntimeUID))
}

func (s *Store) trySessionLifecycle(uid string) (func(), bool) {
	if uid == "" {
		return func() {}, true
	}
	keys := []any{uid, sessionCancelKey(uid), sessionAnswerKey(uid)}
	for index, key := range keys {
		if _, busy := s.sessionInputs.LoadOrStore(key, struct{}{}); busy {
			for _, owned := range keys[:index] {
				s.sessionInputs.Delete(owned)
			}
			return nil, false
		}
	}
	return func() {
		for _, key := range keys {
			s.sessionInputs.Delete(key)
		}
	}, true
}
