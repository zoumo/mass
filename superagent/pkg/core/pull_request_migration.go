package core

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

type legacyPullRequest struct {
	PullRequest
	IssueID  string `json:"issueId"`
	Sequence int64  `json:"sequence"`
}

type legacyTopicPullRequests struct {
	topic []legacyPullRequest
	issue []legacyPullRequest
}

func migrateTopicPullRequests(ctx context.Context, tx *sql.Tx) error {
	groups, err := readLegacyPullRequests(ctx, tx)
	if err != nil {
		return err
	}
	for _, topicID := range slices.Sorted(maps.Keys(groups)) {
		group := groups[topicID]
		slices.SortFunc(group.issue, func(a, b legacyPullRequest) int {
			return cmp.Compare(a.Sequence, b.Sequence)
		})
		all := group.topic
		all = append(all, group.issue...)
		links := make([]PullRequest, 0, len(all))
		seen := make(map[string]PullRequest, len(all))
		for _, old := range all {
			link := old.PullRequest
			if existing, ok := seen[link.CanonicalURL]; ok {
				if existing.ThreadID != link.ThreadID || existing.SubscriptionID != link.SubscriptionID {
					return invalidLegacyPullRequests(topicID)
				}
				continue
			}
			if err := verifyLegacyPRSubscription(ctx, tx, link); err != nil {
				return err
			}
			seen[link.CanonicalURL] = link
			links = append(links, link)
		}
		if err := putJSON(ctx, tx, `UPDATE topics SET body=CAST(json_set(body,'$.pullRequests',json(?2)) AS BLOB)
 WHERE id=?1`, links, topicID); err != nil {
			return err
		}
		var raw []byte
		var stored []PullRequest
		err := tx.QueryRowContext(ctx, `SELECT body->'$.pullRequests' FROM topics WHERE id=?`, topicID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return invalidLegacyPullRequests(topicID)
		}
		if err != nil {
			return storageError()
		}
		if json.Unmarshal(raw, &stored) != nil || !slices.Equal(links, stored) {
			return invalidLegacyPullRequests(topicID)
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE issues SET body=CAST(json_remove(body,'$.pullRequests') AS BLOB)
 WHERE json_type(body,'$.pullRequests') IS NOT NULL;
 DROP VIEW IF EXISTS work_pull_requests;`)
	if err != nil {
		return storageError()
	}
	var issueLinksRemain bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issues
 WHERE json_type(body,'$.pullRequests') IS NOT NULL)`).Scan(&issueLinksRemain); err != nil {
		return storageError()
	}
	if issueLinksRemain {
		return problem("failed_precondition", "legacy Issue PR links remain after migration")
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
		return storageError()
	}
	return nil
}

func readLegacyPullRequests(ctx context.Context, tx *sql.Tx) (map[string]*legacyTopicPullRequests, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, '', body->'$.pullRequests' FROM topics
 WHERE json_type(body,'$.pullRequests') IS NOT NULL
 UNION ALL
 SELECT topic_id, id, body->'$.pullRequests' FROM issues
 WHERE json_type(body,'$.pullRequests') IS NOT NULL`)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = rows.Close() }()
	groups := make(map[string]*legacyTopicPullRequests)
	ids := make(map[string]bool)
	sequences := make(map[int64]bool)
	for rows.Next() {
		var topicID, issueID string
		var raw []byte
		if err := rows.Scan(&topicID, &issueID, &raw); err != nil {
			return nil, storageError()
		}
		var links []legacyPullRequest
		if json.Unmarshal(raw, &links) != nil || links == nil {
			return nil, invalidLegacyPullRequests(topicID)
		}
		if len(links) == 0 {
			continue
		}
		for _, link := range links {
			urlErr := validatePullRequestURL(link.CanonicalURL)
			if link.ID == "" || link.TopicID != topicID || link.IssueID != issueID || link.CreatedAt == "" ||
				link.ThreadID != link.CanonicalURL || !validTriggerThreadID(link.ThreadID) || urlErr != nil ||
				link.SubscriptionID == "" || link.Sequence < 1 || ids[link.ID] || sequences[link.Sequence] {
				return nil, invalidLegacyPullRequests(topicID)
			}
			ids[link.ID] = true
			sequences[link.Sequence] = true
		}
		group := groups[topicID]
		if group == nil {
			group = &legacyTopicPullRequests{}
			groups[topicID] = group
		}
		if issueID == "" {
			group.topic = links
		} else {
			group.issue = append(group.issue, links...)
		}
	}
	if rows.Err() != nil {
		return nil, storageError()
	}
	return groups, nil
}

func verifyLegacyPRSubscription(ctx context.Context, tx *sql.Tx, link PullRequest) error {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT subscriptions FROM threads WHERE id=?", link.ThreadID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return invalidLegacyPullRequests(link.TopicID)
	}
	if err != nil {
		return storageError()
	}
	var subs []Subscription
	if err := json.Unmarshal(raw, &subs); err != nil {
		return invalidLegacyPullRequests(link.TopicID)
	}
	matches := 0
	for _, sub := range subs {
		if sub.TopicID == link.TopicID {
			if sub.ID != link.SubscriptionID || sub.ThreadID != link.ThreadID {
				return invalidLegacyPullRequests(link.TopicID)
			}
			matches++
		}
	}
	if matches != 1 {
		return invalidLegacyPullRequests(link.TopicID)
	}
	return nil
}

func invalidLegacyPullRequests(topicID string) error {
	return problem("failed_precondition", "inconsistent legacy PR links or subscriptions for Topic "+topicID)
}
