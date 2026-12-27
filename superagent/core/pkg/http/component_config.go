package http

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

const (
	MaxConfigBytes        = 1 << 20
	ComponentConfigPath   = "/internal/supervisor/core/config"
	ExecutionConfigPath   = "/internal/supervisor/core/execution-config"
	GitHubCredentialPath  = "/internal/supervisor/core/github-credential-check"
	GitHubCredentialSize  = 2 * sha256.Size
	WatchdogMASSPath      = "/internal/supervisor/core/watchdog-mass"
	WatchdogBindingHeader = "X-Superagent-Watchdog-Mass-Binding"
)

type ExecutionConfig struct {
	State string `json:"state"`
}

type WatchdogMASS struct {
	Endpoint  string `json:"endpoint"`
	Socket    string `json:"socket,omitempty"`
	TokenFile string `json:"tokenFile,omitempty"`
	Binding   string `json:"binding"`
}

type ConfigView struct {
	ConfigYAML            string         `json:"configYaml"`
	SavedRevision         uint64         `json:"savedRevision"`
	AppliedRevision       uint64         `json:"appliedRevision"`
	LastEffectiveRevision uint64         `json:"lastEffectiveRevision"`
	PendingRestart        bool           `json:"pendingRestart"`
	LastFailure           *ConfigFailure `json:"lastFailure,omitempty"`
}

type ConfigFailure struct {
	Revision uint64 `json:"revision"`
	Reason   string `json:"reason"`
}

type ConfigUpdate struct {
	ExpectedRevision *uint64 `json:"expectedRevision"`
	ConfigYAML       string  `json:"configYaml"`
}

type ConfigApply struct {
	ExpectedRevision *uint64 `json:"expectedRevision"`
}

func DecodeConfigRequest(w http.ResponseWriter, request *http.Request, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, request.Body, 6*MaxConfigBytes+1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("expected a single JSON configuration request")
	}
	return nil
}
