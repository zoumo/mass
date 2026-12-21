package github_test

import (
	"time"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
)

// These types describe the configuration we send and the public status fields
// that the Trigger CLI tests observe.
type githubConfig struct {
	Dir                string             `yaml:"-"`
	CoreEndpoint       string             `yaml:"-"`
	LabelFilterEnabled bool               `yaml:"labelFilterEnabled,omitempty"`
	Auth               map[string]string  `yaml:"auth"`
	PollSeconds        int                `yaml:"pollIntervalSeconds,omitempty"`
	Repositories       []githubRepository `yaml:"repos,omitempty"`
}

type githubRepository struct {
	Repository   string `yaml:"repo"`
	Prompt       string `yaml:"prompt,omitempty"`
	ReplyEnabled *bool  `yaml:"replyEnabled,omitempty"`
}

type githubStatus struct {
	Source           string                                      `json:"source"`
	AccountID        string                                      `json:"accountId"`
	RateLimitedUntil time.Time                                   `json:"rateLimitedUntil,omitzero"`
	Notifications    githubStreamStatus                          `json:"notifications"`
	Outbox           struct{ Confirmed, Unknown, Uncertain int } `json:"outbox"`
	Repositories     map[string]githubRepositoryStatus           `json:"repositories"`
}

type githubRepositoryStatus struct {
	Streams           map[string]githubStreamStatus `json:"streams"`
	Objects           map[string]githubObjectStatus `json:"objects,omitempty"`
	PendingReadbacks  int                           `json:"pendingReadbacks"`
	Backlog           int                           `json:"backlog"`
	Accepted          uint64                        `json:"accepted"`
	Duplicates        uint64                        `json:"duplicates"`
	LastReceipt       coreclient.Receipt            `json:"lastReceipt,omitzero"`
	LastDeliveryError string                        `json:"lastDeliveryError,omitempty"`
}

type githubObjectStatus struct {
	Kind          string    `json:"kind"`
	Number        int       `json:"number"`
	State         string    `json:"state"`
	Reason        string    `json:"reason,omitempty"`
	CheckedAt     time.Time `json:"checkedAt,omitzero"`
	LastError     string    `json:"lastError,omitempty"`
	InFlight      string    `json:"inFlight,omitempty"`
	NextAttemptAt time.Time `json:"nextAttemptAt,omitzero"`
	ReadbackState string    `json:"readbackState,omitempty"`
}

type githubStreamStatus struct {
	State         string            `json:"state"`
	NextAttemptAt time.Time         `json:"nextAttemptAt"`
	LastSuccessAt time.Time         `json:"lastSuccessAt,omitzero"`
	CI            *githubCISnapshot `json:"ci,omitempty"`
	TestMergeSHA  string            `json:"testMergeSha,omitempty"`
	LastError     string            `json:"lastError,omitempty"`
}

type githubCISnapshot struct {
	Head githubCIRevision `json:"head"`
}

type githubCIRevision struct {
	SHA     string           `json:"sha"`
	Actions []githubCISignal `json:"actions"`
}

type githubCISignal struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	Attempt    int    `json:"attempt"`
}
