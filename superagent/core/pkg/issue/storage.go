package issue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

const (
	IssueBindingID    = storage.CurrentWorkBindingID
	SummaryProjection = `json_remove(json_set(` + storage.WorkItemProjection + `,'$.summary',json(work_items.summary)),
 CASE WHEN work_items.summary IS NULL THEN '$.summary' ELSE '$.unused' END)`
	Projection = `json_patch(` + SummaryProjection + `,json_object('sessionBindingId',` + IssueBindingID + `,
 'pullRequests',json(NULLIF(work_items.pull_requests,'[]'))))`
	WithSubscriptionsProjection = `json_replace(` + Projection + `,'$.pullRequests',(
 SELECT json_group_array(json_patch(pr.value,json_object('subscriptionId',sub.id)) ORDER BY pr.key)
 FROM json_each(work_items.pull_requests) pr
 LEFT JOIN thread_subscriptions sub ON sub.issue_id=work_items.id AND sub.thread_id=pr.value->>'$.threadId'
))`
)

func readJSON(ctx context.Context, tx *sql.Tx, query string, dest any, args ...any) error {
	var body []byte
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Problem("not_found", "resource not found")
		}
		return storageError()
	}
	if json.Unmarshal(body, dest) != nil {
		return storageError()
	}
	return nil
}

// Read loads an Issue and its current non-retired SessionBinding identity.
func Read(ctx context.Context, tx *sql.Tx, id string) (Issue, error) {
	return storage.ReadWorkItem[Issue](ctx, tx, Projection, "issue", id, "")
}

func Save(ctx context.Context, tx *sql.Tx, value *Issue) error {
	pulls := json.RawMessage("[]")
	if len(value.PullRequests) > 0 {
		data, err := json.Marshal(value.PullRequests)
		if err != nil {
			return storageError()
		}
		pulls = data
	}
	item := storage.WorkItem{
		ID: value.ID, Title: value.Title, Workspace: value.Workspace, Status: value.Status,
		Revision: value.Revision, CreatedAt: value.CreatedAt, Summary: value.Summary,
		StatusContent: value.StatusContent, PullRequests: pulls,
	}
	at, err := item.Update(ctx, tx, "issue", value.Revision-1)
	if err == nil {
		value.UpdatedAt = at
	}
	return err
}

func storageError() *model.Error {
	return model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}
