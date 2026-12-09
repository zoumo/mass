package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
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
	SessionUID string `json:"sessionUid,omitempty"`
	State      string `json:"state"`
	Current    bool   `json:"current"`
	ActivityAt string `json:"activityAt"`
}

const currentSessionBinding = `CASE WHEN b.state<>'revoked' AND coalesce(b.body->>'$.retiredAt','')=''
  THEN coalesce(CASE b.role
   WHEN 'router' THEN 1
   WHEN 'issue' THEN i.body->>'$.sessionBindingId'=b.id
   WHEN 'ticket' THEN t.body->>'$.currentSessionBindingId'=b.id
  END,0) ELSE 0 END`

const sessionWorkspaceFacts = `
 SELECT b.id,b.seq,b.role,b.owner_id,
 coalesce(CASE WHEN b.role='ticket' THEN t.body->>'$.title' ELSE i.body->>'$.title' END,'') AS owner_title,
 coalesce(i.id,CASE b.role WHEN 'issue' THEN b.owner_id WHEN 'ticket' THEN t.issue_id END,'') AS issue_id,
 coalesce(i.body->>'$.title','') AS issue_title,
 coalesce(b.body->>'$.namespace','') AS namespace,coalesce(b.body->>'$.name','') AS name,
 b.body->>'$.sessionId' AS session_id,b.body->>'$.sessionUid' AS session_uid,b.state,
 ` + currentSessionBinding + ` AS is_current,
 max(b.created_at,coalesce(b.body->>'$.workObservation.observedAt',''),coalesce(b.body->>'$.stop.observedAt',''),
  coalesce(b.body->>'$.close.at',''),coalesce(b.body->>'$.retiredAt',''),coalesce(b.body->>'$.recovery.completedAt',''),
  coalesce(d.sent_at,d.created_at,''),
  coalesce(CASE b.role
   WHEN 'issue' THEN CASE WHEN i.body->>'$.sessionBindingId'=b.id THEN i.updated_at END
   WHEN 'ticket' THEN CASE WHEN t.body->>'$.currentSessionBindingId'=b.id THEN t.updated_at END
   WHEN 'router' THEN CASE WHEN b.state<>'revoked' THEN (
    SELECT max(sent_at) FROM internal_events WHERE json_extract(recipient,'$.kind')='router' AND created_at>=b.created_at
   ) END
  END,'')) AS activity_at
 FROM session_bindings b
 LEFT JOIN tickets t ON b.role='ticket' AND t.id=b.owner_id
 LEFT JOIN issues i ON i.id=CASE b.role WHEN 'issue' THEN b.owner_id WHEN 'ticket' THEN t.issue_id END
 LEFT JOIN internal_events d ON d.event_id=b.body->>'$.startEventId'`

const sessionWorkspaceProjection = `json_object('id',id,'role',role,'ownerId',owner_id,'ownerTitle',owner_title,
 'issueId',issue_id,'issueTitle',issue_title,'namespace',namespace,'name',name,'state',state,
 'sessionId',coalesce(session_id,''),'sessionUid',coalesce(session_uid,''),
 'current',json(CASE WHEN is_current THEN 'true' ELSE 'false' END),'activityAt',activity_at)`

func (s *Store) listSessionWorkspace(ctx context.Context, limit int, role, search, token string) (Page, error) {
	switch role {
	case "", "router", "issue", "ticket":
	default:
		return Page{}, problem("invalid_argument", "unknown Session role")
	}
	search = strings.ToLower(strings.TrimSpace(search))
	c := cursor{Kind: "session-bindings", Mode: "workspace", Filter: search, OwnerType: role, Newest: true}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Page{}, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if token != "" {
		if err := c.resume(token); err != nil {
			return Page{}, err
		}
	} else if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(seq),0) FROM session_bindings`).Scan(&c.Upper); err != nil {
		return Page{}, storageError()
	}
	return readListPage(ctx, tx, `WITH bindings AS (`+sessionWorkspaceFacts+` WHERE b.seq<=:upper AND (:role='' OR b.role=:role))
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
	err := s.db.QueryRowContext(ctx, `SELECT `+sessionWorkspaceProjection+` FROM (`+sessionWorkspaceFacts+` WHERE b.id=?)`, id).Scan(&entry)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, problem("not_found", "Session Binding not found")
	case err != nil:
		return nil, storageError()
	default:
		return entry, nil
	}
}

func (s *Store) requireWorkspaceHistoryIdentity(ctx context.Context, b SessionBinding, live bool) error {
	var verified bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM session_bindings b
 WHERE b.id=? AND b.body->>'$.sessionId'=? AND b.body->>'$.sessionUid'=?
 AND (NOT ? OR (b.role='router' AND b.state<>'revoked' AND coalesce(b.body->>'$.retiredAt','')=''))
 AND NOT EXISTS (
  SELECT 1 FROM session_bindings next
  WHERE next.role=b.role AND next.owner_id=b.owner_id AND next.generation>b.generation
  AND next.body->>'$.sessionId'=b.body->>'$.sessionId')
 )`, b.ID, b.SessionID, b.SessionUID, live).Scan(&verified)
	if err != nil {
		return storageError()
	}
	if !verified {
		return workspaceHistoryIdentityError("MASS history cannot be attributed to this Session Binding")
	}
	return nil
}
