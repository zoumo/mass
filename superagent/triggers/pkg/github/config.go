package github

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

const (
	githubSource       = triggeridentity.GitHubSource
	coreTokenEnv       = "SUPERAGENT_TRIGGER_TOKEN"
	coreEndpointEnv    = "SUPERAGENT_CORE_ENDPOINT"
	githubStatusListen = "127.0.0.1:0"
)

type githubConfig struct {
	AccountID          string             `yaml:"-"`
	CoreEndpoint       string             `yaml:"-"`
	DatabasePath       string             `yaml:"-"`
	LabelFilterEnabled bool               `yaml:"labelFilterEnabled"`
	Auth               githubAuth         `yaml:"auth"`
	PollSeconds        int                `yaml:"pollIntervalSeconds"`
	Repositories       []githubRepository `yaml:"repos"`
}

type githubRepository struct {
	Repository   string `yaml:"repo"`
	Prompt       string `yaml:"prompt,omitempty"`
	ReplyEnabled *bool  `yaml:"replyEnabled,omitempty"`
}

func (r githubRepository) repliesEnabled() bool {
	return r.ReplyEnabled != nil && *r.ReplyEnabled
}

func loadGitHubConfig(path string, section io.Reader, coreEndpoint string) (githubConfig, error) {
	return loadGitHubConfigFrom(path, section, coreEndpoint, false)
}

func loadGitHubConfigFrom(path string, section io.Reader, coreEndpoint string, supervised bool) (githubConfig, error) {
	c := githubConfig{PollSeconds: 60}
	var stateFile string
	standalone := section == nil
	var raw []byte
	if standalone {
		var err error
		raw, err = os.ReadFile(path)
		if err != nil {
			return c, errors.New("cannot open configuration")
		}
	} else {
		var err error
		raw, err = io.ReadAll(section)
		if err != nil {
			return c, errors.New("invalid configuration YAML")
		}
	}
	if err := validateGitHubLabelFilterYAML(raw); err != nil {
		return c, err
	}
	if standalone || supervised {
		if err := trigger.DecodeYAML(path, bytes.NewReader(raw), &c); err != nil {
			return c, err
		}
	} else {
		composed := struct {
			githubConfig `yaml:",inline"`
			StateFile    string `yaml:"stateFile"`
		}{githubConfig: c}
		if err := trigger.DecodeYAML(path, bytes.NewReader(raw), &composed); err != nil {
			return c, err
		}
		c, stateFile = composed.githubConfig, composed.StateFile
		if stateFile != "" && !filepath.IsAbs(stateFile) {
			return c, errors.New("stateFile must be an absolute path in a resolved Compose section")
		}
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return c, errors.New("cannot resolve GitHub Trigger configuration path")
	}
	c.DatabasePath = stateFile
	if c.DatabasePath == "" {
		c.DatabasePath = filepath.Join(filepath.Dir(absolutePath), "trigger-state", "github.sqlite")
	}
	if err := c.Auth.validate(filepath.Dir(absolutePath)); err != nil {
		return c, err
	}
	if standalone {
		coreEndpoint = os.Getenv(coreEndpointEnv)
	}
	c.CoreEndpoint = coreEndpoint
	if c.PollSeconds < 1 || c.PollSeconds > 86400 {
		return c, errors.New("pollIntervalSeconds must be between 1 and 86400")
	}
	if err := trigger.ValidateCoreEndpoint(c.CoreEndpoint); err != nil {
		return c, err
	}
	seen := make(map[string]bool)
	for i := range c.Repositories {
		repo := &c.Repositories[i]
		repo.Repository = strings.ToLower(repo.Repository)
		if !triggeridentity.ValidGitHubRepository(repo.Repository) || seen[repo.Repository] {
			return c, errors.New("repos must contain unique GitHub.com owner/repo names")
		}
		if len(repo.Prompt) > 4096 {
			return c, errors.New("repo prompt exceeds 4096 UTF-8 bytes")
		}
		if repo.ReplyEnabled == nil {
			repo.ReplyEnabled = new(true)
		}
		seen[repo.Repository] = true
	}
	return c, nil
}

func validateGitHubLabelFilterYAML(raw []byte) error {
	var fields map[string]any
	if yaml.Unmarshal(raw, &fields) != nil {
		return errors.New("invalid configuration YAML")
	}
	value, ok := fields["labelFilterEnabled"]
	if !ok {
		return nil
	}
	if _, ok := value.(bool); !ok {
		return errors.New("invalid configuration YAML")
	}
	return nil
}

func (c githubConfig) repository(name string) (githubRepository, bool) {
	if len(c.Repositories) == 0 {
		return githubRepository{Repository: name}, true
	}
	for _, repo := range c.Repositories {
		if repo.Repository == name {
			return repo, true
		}
	}
	return githubRepository{}, false
}
