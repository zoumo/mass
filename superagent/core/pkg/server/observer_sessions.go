package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

type sessionWorkspaceEntry struct {
	ID         string `json:"id"`
	Role       string `json:"role"`
	OwnerID    string `json:"ownerId"`
	OwnerTitle string `json:"ownerTitle"`
	IssueID    string `json:"issueId"`
	IssueTitle string `json:"issueTitle"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	SessionID  string `json:"sessionId,omitempty"`
	Generation int    `json:"generation"`
	State      string `json:"state"`
	LastError  string `json:"lastError,omitempty"`
	Current    bool   `json:"current"`
	ActivityAt string `json:"activityAt"`

	RuntimeRef     string                          `json:"runtimeRef"`
	Config         sessionpkg.BindingConfig        `json:"config"`
	ConfigRevision int                             `json:"configRevision"`
	ConfigChange   *sessionpkg.BindingConfigChange `json:"configChange,omitempty"`
}

const (
	currentSessionBinding = `b.retired_at IS NULL`
	visibleSessionBinding = `(b.session_uid IS NOT NULL OR (b.state='unassigned' AND ` + currentSessionBinding + `))`
)

const sessionWorkspaceFacts = `
 SELECT b.id,b.seq,b.role,b.owner_id,
 coalesce(CASE WHEN b.role='ticket' THEN t.title ELSE i.title END,'') AS owner_title,
 coalesce(i.id,CASE b.role WHEN 'issue' THEN b.owner_id WHEN 'ticket' THEN t.parent_id END,'') AS issue_id,
 coalesce(i.title,'') AS issue_title,
 coalesce(b.body->>'$.namespace','') AS namespace,coalesce(b.body->>'$.name','') AS name,
 CASE WHEN b.session_uid=(b.body->>'$.namespace')||'/'||(b.body->>'$.name') THEN b.body->>'$.sessionId' END AS session_id,
 b.generation,b.state,
 b.runtime_ref,b.body->>'$.config' AS config,b.body->>'$.configRevision' AS config_revision,
 json_remove(b.body->>'$.configChange','$.nextCheckAt') AS config_change,
 CASE WHEN b.body->>'$.archive' IS NOT NULL THEN 'archive_pending'
 WHEN b.body->>'$.lastError'='session_archived' THEN 'session_archived' ELSE '' END AS archive_error,
 ` + currentSessionBinding + ` AS is_current,
 max(b.created_at,coalesce(b.body->>'$.stop.observedAt',''),
  coalesce(b.body->>'$.close.at',''),coalesce(b.body->>'$.retiredAt',''),coalesce(b.body->>'$.recovery.completedAt',''),
  coalesce(d.sent_at,d.created_at,''),
  coalesce(CASE b.role
   WHEN 'issue' THEN CASE WHEN b.retired_at IS NULL THEN i.updated_at END
   WHEN 'ticket' THEN CASE WHEN b.retired_at IS NULL THEN t.updated_at END
   WHEN 'router' THEN CASE WHEN b.state<>'revoked' THEN (
    SELECT max(sent_at) FROM internal_events WHERE receiver_kind='router' AND created_at>=b.created_at
   ) END
  END,'')) AS activity_at
 FROM session_bindings b
 LEFT JOIN work_items t ON t.type='ticket' AND b.role='ticket' AND t.id=b.owner_id
 LEFT JOIN work_items i ON i.type='issue' AND i.id=CASE b.role WHEN 'issue' THEN b.owner_id WHEN 'ticket' THEN t.parent_id END
 LEFT JOIN internal_events d ON d.event_id=b.body->>'$.startEventId'`

const sessionWorkspaceProjection = `json_patch(json_object('id',id,'role',role,'ownerId',owner_id,'ownerTitle',owner_title,
 'issueId',issue_id,'issueTitle',issue_title,'namespace',namespace,'name',name,'state',state,'lastError',archive_error,
 'sessionId',coalesce(session_id,''),'generation',generation,
 'current',json(CASE WHEN is_current THEN 'true' ELSE 'false' END),'activityAt',activity_at,
 'runtimeRef',runtime_ref,'config',json(config),'configRevision',config_revision),
 json_object('configChange',json_remove(config_change,'$.sessionUid')))`

func (s *Store) listSessionWorkspace(ctx context.Context, limit int, role, search, token string) (model.Page, error) {
	switch role {
	case "", "router", "issue", "ticket":
	default:
		return model.Page{}, model.Problem("invalid_argument", "unknown Session role")
	}
	search = strings.ToLower(strings.TrimSpace(search))
	c := cursor{Kind: "session-bindings", Mode: "workspace", Filter: search, OwnerType: role, Newest: true}
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return model.Page{}, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if token != "" {
		if err := c.resume(token); err != nil {
			return model.Page{}, err
		}
	} else if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(seq),0) FROM session_bindings`).Scan(&c.Upper); err != nil {
		return model.Page{}, storageError()
	}
	return readListPage(ctx, tx, `WITH bindings AS (`+sessionWorkspaceFacts+` WHERE `+visibleSessionBinding+` AND b.seq<=:upper AND (:role='' OR b.role=:role))
 SELECT `+sessionWorkspaceProjection+`,activity_at,id FROM bindings
 WHERE (:search='' OR instr(lower(id),:search)>0 OR instr(lower(name),:search)>0 OR instr(lower(session_id),:search)>0
 OR instr(lower(owner_id),:search)>0 OR instr(lower(owner_title),:search)>0)
 AND (:afterAt='' OR (activity_at,id)<(:afterAt,:afterId))
 ORDER BY activity_at DESC,id DESC LIMIT :limit`, []any{
		sql.Named("upper", c.Upper), sql.Named("role", role), sql.Named("search", search),
		sql.Named("afterAt", c.At), sql.Named("afterId", c.ID), sql.Named("limit", limit+1),
	}, limit, c)
}

func (s *Store) getSessionWorkspaceEntry(ctx context.Context, id string) (json.RawMessage, error) {
	var entry []byte
	err := s.database().QueryRowContext(ctx, `SELECT `+sessionWorkspaceProjection+` FROM (`+sessionWorkspaceFacts+` WHERE `+visibleSessionBinding+` AND b.id=?)`, id).Scan(&entry)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, model.Problem("not_found", "Session Binding not found")
	case err != nil:
		return nil, storageError()
	default:
		return entry, nil
	}
}

func (s *Store) requireWorkspaceHistoryIdentity(ctx context.Context, b sessionpkg.SessionBinding, live bool) error {
	var verified bool
	err := s.database().QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM session_bindings b
 WHERE b.id=? AND b.body->>'$.sessionId'=? AND b.generation=? AND b.body->>'$.namespace'=? AND b.body->>'$.name'=?
 AND (NOT ? OR (b.role='router' AND b.state<>'revoked' AND coalesce(b.body->>'$.retiredAt','')=''))
 )`, b.ID, b.SessionID, b.Generation, b.Namespace, b.Name, live).Scan(&verified)
	if err != nil {
		return storageError()
	}
	if !verified {
		return workspaceHistoryIdentityError("MASS history cannot be attributed to this Session Binding")
	}
	return nil
}
