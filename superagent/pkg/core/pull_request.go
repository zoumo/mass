package core

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

func validatePullRequestURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" || u.User != nil ||
		(u.Scheme != "https" && u.Scheme != "http") || strings.ContainsAny(raw, " \t\r\n\\") {
		return problem("invalid_argument", "PR URL must be an absolute HTTP(S) resource URL without credentials")
	}
	if _, err := url.QueryUnescape(u.RawQuery); err != nil {
		return problem("invalid_argument", "PR URL has invalid query escaping")
	}
	return nil
}

type PullRequest struct {
	ID             string `json:"id"`
	CanonicalURL   string `json:"canonicalUrl"`
	TopicID        string `json:"topicId"`
	ThreadID       string `json:"threadId"`
	SubscriptionID string `json:"subscriptionId"`
	CreatedAt      string `json:"createdAt"`
}

// addTopicPullRequests updates the in-memory Topic. The caller persists it in
// the same transaction as the Threads and subscriptions.
func addTopicPullRequests(ctx context.Context, tx *sql.Tx, topic *Topic, urls []string) error {
	for _, canonicalURL := range urls {
		if slices.ContainsFunc(topic.PullRequests, func(link PullRequest) bool { return link.CanonicalURL == canonicalURL }) {
			continue
		}
		link := PullRequest{
			ID:           fmt.Sprintf("%s-pr%d", topic.ID, len(topic.PullRequests)+1),
			CanonicalURL: canonicalURL, TopicID: topic.ID, ThreadID: canonicalURL, CreatedAt: now(),
		}
		if err := upsertThread(ctx, tx, link.ThreadID, link.CreatedAt, ""); err != nil {
			return err
		}
		subID, err := ensureSubscription(ctx, tx, Subscription{
			TopicID: topic.ID, ThreadID: link.ThreadID, CreatedAt: link.CreatedAt,
		})
		if err != nil {
			return err
		}
		link.SubscriptionID = subID
		topic.PullRequests = append(topic.PullRequests, link)
	}
	return nil
}
