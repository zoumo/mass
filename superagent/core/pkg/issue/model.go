// Package issue owns Issue mutation, pull-request subscriptions, and the
// persistence contracts used by the Core composition root.
package issue

import "github.com/zoumo/mass/superagent/core/pkg/model"

type Issue struct {
	ID               string                   `json:"id"`
	Title            string                   `json:"title"`
	Summary          *model.StructuredContent `json:"summary,omitempty"`
	PullRequests     []PullRequest            `json:"pullRequests,omitempty"`
	Workspace        string                   `json:"workspace"`
	Status           string                   `json:"status"`
	Revision         int                      `json:"revision"`
	SessionBindingID string                   `json:"sessionBindingId,omitempty"`
	CreatedAt        string                   `json:"createdAt"`
	UpdatedAt        string                   `json:"updatedAt"`
	StatusContent    *model.StructuredContent `json:"statusContent,omitempty"`
}

type Binding struct {
	ID           string
	Role         string
	OwnerID      string
	IssueID      string
	TicketID     string
	State        string
	SessionID    string
	SessionUID   string
	StartEventID string
}

type EventReference struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Inline bool   `json:"inline,omitempty" hidden:"true"`
}

type CreateRequest struct {
	Title     string
	Workspace string
}

type PullRequest struct {
	ID             string `json:"id"`
	CanonicalURL   string `json:"canonicalUrl"`
	IssueID        string `json:"issueId"`
	ThreadID       string `json:"threadId"`
	SubscriptionID string `json:"subscriptionId,omitempty" doc:"Current subscription for this Issue and Thread. Absent after unsubscribe."`
	CreatedAt      string `json:"createdAt"`
}
