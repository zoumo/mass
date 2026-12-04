// Package exporter mirrors Superagent Topics and Issues into Multica.
package exporter

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Config struct {
	CoreEndpoint       string        `json:"coreEndpoint,omitempty"`
	CoreID             string        `json:"coreId,omitempty"`
	TopicCreatedAtFrom string        `json:"topicCreatedAtFrom,omitempty"`
	StateFile          string        `json:"stateFile,omitempty"`
	Interval           string        `json:"interval,omitempty"`
	PageSize           int           `json:"pageSize,omitempty"`
	IncludeSummaries   bool          `json:"includeSummaries,omitempty"`
	Multica            MulticaConfig `json:"multica,omitzero"`
}

type MulticaConfig struct {
	Binary    string `json:"binary,omitempty"`
	Profile   string `json:"profile,omitempty"`
	ServerURL string `json:"serverUrl,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Project   string `json:"project,omitempty"`
}

func DefaultConfig() Config {
	return Config{
		CoreEndpoint: "http://127.0.0.1:24370",
		CoreID:       "mass",
		StateFile:    "~/.local/state/superagent-exporter/state.json",
		Interval:     "1m",
		PageSize:     50,
		Multica: MulticaConfig{
			Binary:    "multica",
			ServerURL: "https://antmultica.alipay.com",
			Workspace: "zoumo-zj",
			Project:   "mass",
		},
	}
}

func LoadConfig(path string) (Config, error) {
	config := DefaultConfig()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return Config{}, err
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return Config{}, err
		}
	}
	if config.Multica.Binary == "" {
		config.Multica.Binary = "multica"
	}
	if config.StateFile == "" {
		config.StateFile = DefaultConfig().StateFile
	}
	config.StateFile = expandHome(config.StateFile)
	if err := config.Validate(); err != nil {
		return Config{}, err
	}
	return config, nil
}

func (c Config) Validate() error {
	switch {
	case !validEndpoint(c.CoreEndpoint):
		return errors.New("coreEndpoint must be an HTTP(S) URL without credentials, query, or fragment")
	case strings.TrimSpace(c.CoreID) == "":
		return errors.New("coreId is required")
	case strings.TrimSpace(c.StateFile) == "":
		return errors.New("stateFile is required")
	case strings.TrimSpace(c.Multica.Binary) == "":
		return errors.New("multica.binary is required")
	case c.Multica.ServerURL != "" && !validEndpoint(c.Multica.ServerURL):
		return errors.New("multica.serverUrl must be an HTTP(S) URL without credentials, query, or fragment")
	case strings.TrimSpace(c.Multica.Workspace) == "":
		return errors.New("multica.workspace is required")
	case strings.TrimSpace(c.Multica.Project) == "":
		return errors.New("multica.project is required")
	case c.PageSize < 1 || c.PageSize > 200:
		return errors.New("pageSize must be between 1 and 200")
	}
	if c.TopicCreatedAtFrom != "" {
		if _, err := time.Parse(time.RFC3339Nano, c.TopicCreatedAtFrom); err != nil {
			return errors.New("topicCreatedAtFrom must be RFC 3339")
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

func (c Config) DetailURL(kind, id string) string {
	return c.Endpoint() + "/console/" + kind + "?id=" + url.QueryEscape(id)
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
