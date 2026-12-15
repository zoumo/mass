package core

type PullRequest struct {
	ID             string `json:"id"`
	CanonicalURL   string `json:"canonicalUrl"`
	IssueID        string `json:"issueId"`
	ThreadID       string `json:"threadId"`
	SubscriptionID string `json:"subscriptionId"`
	CreatedAt      string `json:"createdAt"`
}
