package core

import (
	"github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type Issue struct {
	ID               string                   `json:"id"`
	Title            string                   `json:"title"`
	Summary          *model.StructuredContent `json:"summary,omitempty"`
	PullRequests     []issue.PullRequest      `json:"pullRequests,omitempty"`
	Workspace        string                   `json:"workspace"`
	Status           string                   `json:"status"`
	Revision         int                      `json:"revision"`
	SessionBindingID string                   `json:"sessionBindingId,omitempty"`
	CreatedAt        string                   `json:"createdAt"`
	UpdatedAt        string                   `json:"updatedAt"`
	StatusContent    *model.StructuredContent `json:"statusContent,omitempty"`
}
