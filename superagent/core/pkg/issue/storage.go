package issue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

const (
	issueBindingID              = `(SELECT id FROM session_bindings WHERE role='issue' AND owner_id=issues.id AND retired_at IS NULL)`
	IssueBindingID              = issueBindingID
	Projection                  = `json_patch(issues.body,json_object('sessionBindingId',` + issueBindingID + `))`
	WithSubscriptionsProjection = `json_replace(` + Projection + `,'$.pullRequests',(
 SELECT json_group_array(json_patch(pr.value,json_object('subscriptionId',sub.id)) ORDER BY pr.key)
 FROM json_each(issues.body,'$.pullRequests') pr
 LEFT JOIN thread_subscriptions sub ON sub.issue_id=issues.id AND sub.thread_id=pr.value->>'$.threadId'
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
	row, err := storage.EntClientForTx(tx).Issue.Query().Where(issue.BusinessIDEQ(id)).Select(issue.FieldBody).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return Issue{}, model.Problem("not_found", "resource not found")
		}
		return Issue{}, storageError()
	}
	var value Issue
	if json.Unmarshal(row.Body, &value) != nil {
		return Issue{}, storageError()
	}
	value.ID = id
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(`+issueBindingID+`,'') FROM issues WHERE id=?`, id).Scan(&value.SessionBindingID); err != nil {
		return Issue{}, storageError()
	}
	return value, nil
}

// Save persists an Issue while preserving Core's monotonic change cursor.
func Save(ctx context.Context, tx *sql.Tx, value *Issue) error {
	at, err := storage.NextUpdatedAt(ctx, tx, value.CreatedAt)
	if err != nil {
		return err
	}
	value.UpdatedAt = at
	stored := *value
	stored.SessionBindingID = ""
	body, err := json.Marshal(stored)
	if err != nil {
		return storageError()
	}
	if _, err := tx.ExecContext(ctx, "UPDATE issues SET body=?,updated_at=? WHERE id=?", body, at, value.ID); err != nil {
		return storageError()
	}
	return nil
}

func storageError() *model.Error {
	return model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}
