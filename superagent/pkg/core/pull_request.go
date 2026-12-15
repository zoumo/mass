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
	IssueID        string `json:"issueId"`
	ThreadID       string `json:"threadId"`
	SubscriptionID string `json:"subscriptionId"`
	CreatedAt      string `json:"createdAt"`
}

// addIssuePullRequests updates the in-memory Issue. The caller persists it in
// the same transaction as the Threads and subscriptions.
func addIssuePullRequests(ctx context.Context, tx *sql.Tx, issue *Issue, urls []string) error {
	for _, canonicalURL := range urls {
		if slices.ContainsFunc(issue.PullRequests, func(link PullRequest) bool { return link.CanonicalURL == canonicalURL }) {
			continue
		}
		link := PullRequest{
			ID:           fmt.Sprintf("%s-pr%d", issue.ID, len(issue.PullRequests)+1),
			CanonicalURL: canonicalURL, IssueID: issue.ID, ThreadID: canonicalURL, CreatedAt: now(),
		}
		if _, err := upsertThread(ctx, tx, link.ThreadID, "", "", link.CreatedAt, ""); err != nil {
			return err
		}
		subID, err := ensureSubscription(ctx, tx, Subscription{
			IssueID: issue.ID, ThreadID: link.ThreadID, CreatedAt: link.CreatedAt,
		})
		if err != nil {
			return err
		}
		link.SubscriptionID = subID
		issue.PullRequests = append(issue.PullRequests, link)
	}
	return nil
}
