package server

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
)

// Freeze delivery membership before ranking. A return can promote a Message
// that was already present when the first page was read.
const routerMessagePage = `
WITH ranked AS (
 SELECT d.message_id,d.event_id,d.created_at,
 row_number() OVER (PARTITION BY d.message_id ORDER BY d.created_at DESC,d.seq DESC) AS position
 FROM routing_events d
 WHERE d.seq<=?1 AND (%s)
), page AS (
 SELECT r.message_id,r.event_id,r.created_at,trigger_messages.source,trigger_messages.routing_state,
 ` + observerRouting + ` AS routing,
 substr(` + observerMessagePreview + `,1,240) AS preview
 FROM ranked r JOIN trigger_messages ON trigger_messages.id=r.message_id
 WHERE position=1 AND (?2='' OR (r.created_at,r.message_id)<(?2,?3))
 ORDER BY r.created_at DESC,r.message_id DESC LIMIT ?4
)
SELECT json_object(
 'id',p.message_id,'text',p.preview,'source',p.source,'state',p.routing_state,'routing',json(p.routing),
 'activityAt',p.created_at,'activityId',p.event_id,'activityKind',a.kind,'returnedEventId',a.returned_event_id,
 'activitySender',json_extract(a.sender,'$.kind'),
 'activityReason',substr(json_extract(a.internal_info,'$'),1,240),'activityIssueId',a.issue_id,
 'activityIssueTitle',t.title,
 'targets',json((SELECT json_group_array(json_object('id',d.event_id,'issueId',d.issue_id,
 'sender',json_extract(d.sender,'$.kind'),'status',d.status,
 'title',target.title,'reason',substr(json_extract(d.internal_info,'$'),1,240)) ORDER BY d.created_at,d.seq)
 FROM routing_events d LEFT JOIN work_items target ON target.type='issue' AND target.id=d.issue_id
 WHERE d.message_id=p.message_id AND ` + routing.ActiveRoutePredicate + `))),
 p.created_at,p.message_id
FROM page p JOIN routing_events a ON a.event_id=p.event_id
LEFT JOIN work_items t ON t.type='issue' AND t.id=a.issue_id
ORDER BY p.created_at DESC,p.message_id DESC`

func (s *Store) observerRouterMessages(ctx context.Context, q QueryRequest, includeDirect bool) (model.Page, error) {
	if q.Limit < 1 || q.Limit > 200 || q.ThreadID != "" || q.TicketID != "" || q.IssueID != "" {
		return model.Page{}, model.Problem("invalid_argument", "router-messages accepts a limit between 1 and 200 and an optional messageId")
	}
	c := cursor{Kind: "router-messages", Parent: q.MessageID, Newest: true}
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return model.Page{}, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if q.Cursor == "" {
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(rowid),0) FROM internal_events").Scan(&c.Upper); err != nil {
			return model.Page{}, storageError()
		}
	} else if err := c.resume(q.Cursor); err != nil {
		return model.Page{}, err
	}
	args := []any{c.Upper, c.At, c.ID, q.Limit + 1}
	filter := "(json_extract(d.recipient,'$.kind')='router' OR json_extract(d.sender,'$.kind')='router')"
	if q.MessageID != "" {
		if includeDirect {
			filter = "d.message_id=?5"
		} else {
			filter += " AND d.message_id=?5"
		}
		args = append(args, q.MessageID)
	}
	return readListPage(ctx, tx, fmt.Sprintf(routerMessagePage, filter), args, q.Limit, c)
}
