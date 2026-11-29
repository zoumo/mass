package github_test

import (
	"time"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
)

// These types describe the configuration we send and the public status fields
// that the Trigger CLI tests observe.
type githubConfig struct {
	GitHubTokenEnv string             `yaml:"githubTokenEnv"`
	AccountID      string             `yaml:"accountId"`
	InstanceID     string             `yaml:"instanceId"`
	CoreEndpoint   string             `yaml:"coreEndpoint"`
	TokenEnv       string             `yaml:"coreTokenEnv"`
	Listen         string             `yaml:"statusListen"`
	DatabasePath   string             `yaml:"databasePath"`
	PollSeconds    int                `yaml:"pollIntervalSeconds"`
	RequestMillis  int                `yaml:"requestTimeoutMillis"`
	Repositories   []githubRepository `yaml:"repositories"`
}

type githubRepository struct {
	Repository string `yaml:"repository"`
	Prompt     string `yaml:"prompt,omitempty"`
}

type githubStatus struct {
	Source           string                            `json:"source"`
	InstanceID       string                            `json:"instanceId"`
	RateLimitedUntil time.Time                         `json:"rateLimitedUntil,omitzero"`
	Notifications    githubStreamStatus                `json:"notifications"`
	Repositories     map[string]githubRepositoryStatus `json:"repositories"`
}

type githubRepositoryStatus struct {
	Streams           map[string]githubStreamStatus `json:"streams"`
	PendingReadbacks  int                           `json:"pendingReadbacks"`
	Backlog           int                           `json:"backlog"`
	Accepted          uint64                        `json:"accepted"`
	Duplicates        uint64                        `json:"duplicates"`
	LastReceipt       coreclient.Receipt            `json:"lastReceipt,omitzero"`
	LastDeliveryError string                        `json:"lastDeliveryError,omitempty"`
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
