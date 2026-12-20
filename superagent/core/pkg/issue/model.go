// Package issue owns issue-domain values and service boundaries.
package issue

type PullRequest struct {
	ID             string `json:"id"`
	CanonicalURL   string `json:"canonicalUrl"`
	IssueID        string `json:"issueId"`
	ThreadID       string `json:"threadId"`
	SubscriptionID string `json:"subscriptionId,omitempty" doc:"Current subscription for this Issue and Thread. Absent after unsubscribe."`
	CreatedAt      string `json:"createdAt"`
}
