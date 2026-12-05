// Package exporter mirrors Superagent Issues and Tickets into Multica.
package exporter

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/exporter/mirror"
)

type Config struct {
	CoreEndpoint       string        `json:"coreEndpoint,omitempty"`
	OperatorTokenFile  string        `json:"operatorTokenFile,omitempty"`
	IssueCreatedAtFrom string        `json:"issueCreatedAtFrom,omitempty"`
	StateFile          string        `json:"stateFile,omitempty"`
	Interval           string        `json:"interval,omitempty"`
	PageSize           int           `json:"pageSize,omitempty"`
	Multica            mirror.Config `json:"multica,omitzero"`
}

func DefaultConfig() Config {
	return Config{
		CoreEndpoint: "http://127.0.0.1:24370",
		StateFile:    "~/.local/state/superagent-exporter/state.sqlite",
		Interval:     "1m",
		PageSize:     50,
		Multica:      mirror.Config{Binary: "multica"},
	}
}

func LoadConfig(path string) (Config, error) {
	config := DefaultConfig()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return Config{}, err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return Config{}, err
		}
		if err := checkConfigFields(fields); err != nil {
			return Config{}, err
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return Config{}, err
		}
	}
	config = config.WithDefaults()
	if err := config.Validate(); err != nil {
		return Config{}, err
	}
	return config, nil
}

// WithDefaults fills optional paths and the default CLI name in a copy.
func (c Config) WithDefaults() Config {
	if c.Multica.Binary == "" {
		c.Multica.Binary = "multica"
	}
	if c.StateFile == "" {
		c.StateFile = DefaultConfig().StateFile
	}
	c.StateFile = expandHome(c.StateFile)
	c.OperatorTokenFile = expandHome(c.OperatorTokenFile)
	return c
}

func checkConfigFields(fields map[string]json.RawMessage) error {
	for key := range fields {
		switch strings.ToLower(key) {
		case "legacystatefile", "topiccreatedatfrom":
			return errOldState
		}
	}
	for key, raw := range fields {
		if strings.EqualFold(key, "coreId") {
			return errors.New("remove coreId from exporter configuration and follow the exporter upgrade guide")
		}
		if !strings.EqualFold(key, "multica") {
			continue
		}
		var multica map[string]json.RawMessage
		if err := json.Unmarshal(raw, &multica); err != nil {
			return err
		}
		for name := range multica {
			if strings.EqualFold(name, "serverUrl") {
				return errors.New("remove multica.serverUrl and sign in to the intended server with the Multica CLI")
			}
		}
	}
	return nil
}

func (c Config) Validate() error {
	switch {
	case !validEndpoint(c.CoreEndpoint):
		return errors.New("coreEndpoint must be an HTTP(S) URL without credentials, query, or fragment")
	case strings.TrimSpace(c.OperatorTokenFile) == "":
		return errors.New("operatorTokenFile is required")
	}
	return c.ValidateOptions()
}

// ValidateOptions checks settings that do not depend on a running Core.
func (c Config) ValidateOptions() error {
	switch {
	case strings.TrimSpace(c.StateFile) == "":
		return errors.New("stateFile is required")
	case strings.TrimSpace(c.Multica.Binary) == "":
		return errors.New("multica.binary is required")
	case strings.TrimSpace(c.Multica.Workspace) == "":
		return errors.New("multica.workspace is required")
	case strings.TrimSpace(c.Multica.Project) == "":
		return errors.New("multica.project is required")
	case c.PageSize < 1 || c.PageSize > 200:
		return errors.New("pageSize must be between 1 and 200")
	}
	if c.IssueCreatedAtFrom != "" {
		if _, err := time.Parse(time.RFC3339Nano, c.IssueCreatedAtFrom); err != nil {
			return errors.New("issueCreatedAtFrom must be RFC 3339")
		}
	}
	if _, err := c.PollInterval(); err != nil {
		return err
	}
	return nil
}

func validEndpoint(raw string) bool {
	endpoint, err := url.Parse(raw)
	return err == nil && (endpoint.Scheme == "http" || endpoint.Scheme == "https") &&
		endpoint.Hostname() != "" && endpoint.User == nil &&
		endpoint.RawQuery == "" && !endpoint.ForceQuery && !strings.Contains(raw, "#")
}

func (c Config) PollInterval() (time.Duration, error) {
	if c.Interval == "" {
		return time.Minute, nil
	}
	interval, err := time.ParseDuration(c.Interval)
	if err != nil || interval <= 0 {
		return 0, errors.New("interval must be a positive duration")
	}
	return interval, nil
}

func (c Config) Endpoint() string {
	return strings.TrimRight(c.CoreEndpoint, "/")
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, strings.TrimPrefix(path[1:], "/"))
		}
	}
	return path
}
