package core_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestRoleSessionConfigurationDefaults(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "core.yaml")
	defaultTemplate := core.IssueTemplate{Name: "default", ExecutionProfile: core.ExecutionProfile{RuntimeRef: "codex"}}
	for _, tc := range []struct {
		name, yaml, namespace, workspace string
		router, topic                    core.ExecutionProfile
		template                         core.IssueTemplate
	}{
		{"omitted", "", "superagent", "state/router-workspace", core.ExecutionProfile{RuntimeRef: "claude"}, core.ExecutionProfile{RuntimeRef: "codex"}, defaultTemplate},
		{"empty", "sessions: {}\n", "superagent", "state/router-workspace", core.ExecutionProfile{RuntimeRef: "claude"}, core.ExecutionProfile{RuntimeRef: "codex"}, defaultTemplate},
		{"empty roles", "sessions: {router: {}, topic: {}, issue: {}}\n", "superagent", "state/router-workspace", core.ExecutionProfile{RuntimeRef: "claude"}, core.ExecutionProfile{RuntimeRef: "codex"}, defaultTemplate},
		{
			name:      "partial override",
			yaml:      "sessions: {namespace: custom, router: {model: router-model, workspace: ./other/router}, topic: {effort: high}}\n",
			namespace: "custom", workspace: "other/router",
			router: core.ExecutionProfile{RuntimeRef: "claude", Model: "router-model"}, topic: core.ExecutionProfile{RuntimeRef: "codex", Effort: "high"},
			template: defaultTemplate,
		},
		{
			name:      "explicit templates",
			yaml:      "sessions: {issue: {templates: [{name: custom, runtimeRef: agent, model: issue-model, effort: medium}]}}\n",
			namespace: "superagent", workspace: "state/router-workspace",
			router: core.ExecutionProfile{RuntimeRef: "claude"}, topic: core.ExecutionProfile{RuntimeRef: "codex"},
			template: core.IssueTemplate{Name: "custom", ExecutionProfile: core.ExecutionProfile{RuntimeRef: "agent", Model: "issue-model", Effort: "medium"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "dataDir: ./state\n" + tc.yaml
			corefixture.WriteFile(t, configPath, raw)
			config, err := core.LoadConfig(configPath)
			require.NoError(t, err)
			composed, err := core.LoadComposeConfig(configPath, strings.NewReader(raw))
			require.NoError(t, err)
			require.Equal(t, config.Sessions, composed.Sessions)
			require.Equal(t, tc.namespace, config.Sessions.Namespace)
			require.Equal(t, tc.router, config.Sessions.Router.ExecutionProfile)
			require.Equal(t, filepath.Join(dir, tc.workspace), config.Sessions.Router.Workspace)
			require.Equal(t, tc.topic, config.Sessions.Topic)
			require.Equal(t, []core.IssueTemplate{tc.template}, config.Sessions.Issue.Templates)
			require.NoDirExists(t, config.Sessions.Router.Workspace, "loading configuration must not create the workspace")
		})
	}
	for _, tc := range []struct{ yaml, field string }{
		{"sessions: null\n", "sessions"},
		{"sessions: {router: null}\n", "sessions"},
		{"sessions: {topic: []}\n", "sessions.topic"},
		{"sessions: {issue: null}\n", "sessions"},
		{"sessions: {issue: {templates: [null]}}\n", "sessions.issue.templates"},
		{"listen: 127.0.0.1:0\n", "fixed listen port"},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			corefixture.WriteFile(t, configPath, tc.yaml)
			_, err := core.LoadConfig(configPath)
			require.ErrorContains(t, err, tc.field)
			_, err = core.LoadComposeConfig(configPath, strings.NewReader(tc.yaml))
			require.ErrorContains(t, err, tc.field)
		})
	}
}
