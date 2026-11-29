package dws

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/zoumo/mass/superagent/internal/triggeridentity"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

type directConfig struct {
	Match []matchRule `yaml:"match,omitempty"`
}

type selfChatConfig struct {
	ConversationID string      `yaml:"-"`
	Match          []matchRule `yaml:"match,omitempty"`
}

type groupConfig struct {
	ConversationID string      `yaml:"conversationId"`
	Match          []matchRule `yaml:"match"`
	Prompt         string      `yaml:"prompt,omitempty"`
	ReplyEnabled   bool        `yaml:"replyEnabled,omitempty"`
}

type matchRule struct {
	Prefix   *string `yaml:"prefix,omitempty"`
	Contains *string `yaml:"contains,omitempty"`
	Regex    *string `yaml:"regex,omitempty"`
	pattern  *regexp.Regexp
}

func (rule *matchRule) UnmarshalYAML(node *yaml.Node) error {
	invalidRule := func() error {
		return fmt.Errorf("line %d: match rule requires exactly one nonempty string matcher", node.Line)
	}
	if node.Kind != yaml.MappingNode || len(node.Content) != 2 {
		return invalidRule()
	}
	key, value := node.Content[0], node.Content[1]
	if value.Kind == yaml.AliasNode {
		value = value.Alias
	}
	if value.Kind != yaml.ScalarNode || value.ShortTag() != "!!str" || value.Value == "" {
		return invalidRule()
	}
	switch key.Value {
	case "prefix":
		rule.Prefix = &value.Value
	case "contains":
		rule.Contains = &value.Value
	case "regex":
		rule.Regex = &value.Value
	default:
		return invalidRule()
	}
	return nil
}

func validateRules(scope string, rules []matchRule, required bool) error {
	if required && len(rules) == 0 {
		return fmt.Errorf("%s.match requires at least one rule", scope)
	}
	for i := range rules {
		rule := &rules[i]
		if rule.Prefix == nil && rule.Contains == nil && rule.Regex == nil {
			return fmt.Errorf("%s.match[%d] must configure a matcher", scope, i+1)
		}
		if rule.Regex != nil {
			compiled, err := regexp.Compile(*rule.Regex)
			if err != nil {
				return fmt.Errorf("%s.match[%d] contains an invalid regex", scope, i+1)
			}
			rule.pattern = compiled
		}
	}
	return nil
}

func matchesText(rules []matchRule, text string) bool {
	for _, rule := range rules {
		if rule.Prefix != nil && strings.HasPrefix(text, *rule.Prefix) ||
			rule.Contains != nil && strings.Contains(text, *rule.Contains) ||
			rule.pattern != nil && rule.pattern.MatchString(text) {
			return true
		}
	}
	return false
}

const (
	dwsSource       = "dws"
	coreTokenEnv    = "SUPERAGENT_TRIGGER_TOKEN"
	coreEndpointEnv = "SUPERAGENT_CORE_ENDPOINT"
)

type dwsConfig struct {
	Profile  string          `yaml:"profile,omitempty"`
	Direct   *directConfig   `yaml:"direct,omitempty"`
	SelfChat *selfChatConfig `yaml:"selfChat,omitempty"`
	Groups   []groupConfig   `yaml:"groups,omitempty"`
	Feedback *feedbackConfig `yaml:"feedback,omitempty"`

	DWS           string `yaml:"-"`
	Source        string `yaml:"-"`
	AccountID     string `yaml:"-"`
	SelfID        string `yaml:"-"`
	CoreEndpoint  string `yaml:"-"`
	Listen        string `yaml:"-"`
	DatabasePath  string `yaml:"-"`
	Capacity      int    `yaml:"-"`
	RetryMillis   int    `yaml:"-"`
	RequestMillis int    `yaml:"-"`
}

func loadDWSConfig(path string, section io.Reader, coreEndpoint string) (dwsConfig, error) {
	var c dwsConfig
	if err := trigger.DecodeYAML(path, section, &c); err != nil {
		return c, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return c, errors.New("cannot resolve DWS configuration path")
	}
	if section == nil {
		coreEndpoint = os.Getenv(coreEndpointEnv)
	}
	c.CoreEndpoint = coreEndpoint
	c.Source = dwsSource
	c.DatabasePath = filepath.Join(filepath.Dir(absolute), "trigger-state", "dws.sqlite")
	c.Listen = "127.0.0.1:0"
	c.Capacity, c.RetryMillis, c.RequestMillis = 100, 1000, 5000
	if c.Profile != "" {
		if _, _, err := profileIDs(c.Profile); err != nil {
			return c, err
		}
	}
	if c.Direct == nil && c.SelfChat == nil && len(c.Groups) == 0 {
		return c, errors.New("at least one DWS subscription must be enabled")
	}
	if c.Direct != nil {
		if err := validateRules("direct", c.Direct.Match, true); err != nil {
			return c, err
		}
	}
	if c.SelfChat != nil {
		if err := validateRules("selfChat", c.SelfChat.Match, true); err != nil {
			return c, err
		}
	}
	seenGroups := map[string]bool{}
	for i, group := range c.Groups {
		scope := fmt.Sprintf("groups[%d]", i+1)
		if !validNativeID(group.ConversationID) || seenGroups[group.ConversationID] {
			return c, fmt.Errorf("%s.conversationId must be a unique native group conversation ID", scope)
		}
		seenGroups[group.ConversationID] = true
		if err := validateRules(scope, group.Match, true); err != nil {
			return c, err
		}
		if len(group.Prompt) > 4096 {
			return c, fmt.Errorf("%s.prompt exceeds 4096 UTF-8 bytes", scope)
		}
	}
	if c.Feedback != nil {
		c.Feedback.StatePath = trigger.ResolveSectionPath(absolute, c.Feedback.StatePath)
		if !c.repliesEnabled() {
			return c, errors.New("feedback requires a reply-enabled conversation scope")
		}
		if err := c.Feedback.validate(); err != nil {
			return c, err
		}
		database := filepath.Clean(c.DatabasePath)
		feedbackPath := filepath.Clean(c.Feedback.StatePath)
		evidence := database + ".dws-sends"
		if database == feedbackPath || feedbackPath == evidence || strings.HasPrefix(feedbackPath, evidence+string(filepath.Separator)) {
			return c, errors.New("feedback.statePath must be separate from the queue and send evidence")
		}
	}
	return c, nil
}

func (c dwsConfig) repliesEnabled() bool {
	if c.Direct != nil || c.SelfChat != nil {
		return true
	}
	for _, group := range c.Groups {
		if group.ReplyEnabled {
			return true
		}
	}
	return false
}

func profileIDs(profile string) (corp, account string, err error) {
	corp, account, split := strings.Cut(profile, ":")
	if !split || strings.Contains(account, ":") || !triggeridentity.ValidAccount(corp) || !triggeridentity.ValidAccount(account) {
		return "", "", errors.New("DWS profile must be corpId:userId")
	}
	return corp, account, nil
}

func validNativeID(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}
