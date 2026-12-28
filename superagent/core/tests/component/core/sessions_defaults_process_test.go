package core_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestRoleSessionConfigurationDefaults(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	configPath := filepath.Join(dir, "core.yaml")
	profile := sessionpkg.ExecutionProfile{RuntimeRef: "codex"}
	defaultTemplate := coreserver.TicketTemplate{Name: "default", ExecutionProfile: profile}
	for _, tc := range []struct {
		name, yaml, namespace, workspace string
		router, issue                    sessionpkg.ExecutionProfile
		template                         coreserver.TicketTemplate
	}{
		{"omitted", "", "superagent", "state/router-workspace", sessionpkg.ExecutionProfile{RuntimeRef: "claude"}, sessionpkg.ExecutionProfile{RuntimeRef: "codex"}, defaultTemplate},
		{"empty", "sessions: {}\n", "superagent", "state/router-workspace", sessionpkg.ExecutionProfile{RuntimeRef: "claude"}, sessionpkg.ExecutionProfile{RuntimeRef: "codex"}, defaultTemplate},
		{"empty roles", "sessions: {router: {}, issue: {}, ticket: {}}\n", "superagent", "state/router-workspace", sessionpkg.ExecutionProfile{RuntimeRef: "claude"}, sessionpkg.ExecutionProfile{RuntimeRef: "codex"}, defaultTemplate},
		{
			name:      "partial override",
			yaml:      "sessions: {namespace: custom, router: {model: router-model, workspace: ./other/router}, issue: {effort: high, disableNativeEvents: true}}\n",
			namespace: "custom", workspace: "other/router",
			router: sessionpkg.ExecutionProfile{RuntimeRef: "claude", Model: "router-model"}, issue: sessionpkg.ExecutionProfile{RuntimeRef: "codex", Effort: "high", DisableNativeEvents: true},
			template: defaultTemplate,
		},
		{
			name:      "explicit templates",
			yaml:      "sessions: {ticket: {disableNativeEvents: true, templates: [{name: custom, runtimeRef: agent, model: ticket-model, effort: medium}]}}\n",
			namespace: "superagent", workspace: "state/router-workspace",
			router: sessionpkg.ExecutionProfile{RuntimeRef: "claude"}, issue: sessionpkg.ExecutionProfile{RuntimeRef: "codex"},
			template: coreserver.TicketTemplate{Name: "custom", ExecutionProfile: sessionpkg.ExecutionProfile{RuntimeRef: "agent", Model: "ticket-model", Effort: "medium"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "dataDir: ./state\n" + tc.yaml
			corefixture.WriteFile(t, configPath, raw)
			config, err := coreserver.LoadConfig(configPath)
			require.NoError(t, err)
			managedYAML := "dataDir: ./core\n" + strings.ReplaceAll(tc.yaml, "./other/router", "./core/other/router")
			managed, err := coreserver.LoadSupervisorConfig(configPath, strings.NewReader(managedYAML), "http://127.0.0.1:24370", filepath.Join(filepath.Dir(configPath), "core"), "")
			require.NoError(t, err)
			require.Equal(t, config.Sessions.Ticket, managed.Sessions.Ticket)
			require.Equal(t, config.Sessions.Issue, managed.Sessions.Issue)
			require.Equal(t, config.Sessions.Router.ExecutionProfile, managed.Sessions.Router.ExecutionProfile)
			wantManagedWorkspace := filepath.Join(dir, "core", "router-workspace")
			if tc.workspace == "other/router" {
				wantManagedWorkspace = filepath.Join(dir, "core", tc.workspace)
			}
			require.Equal(t, wantManagedWorkspace, managed.Sessions.Router.Workspace)
			if tc.namespace == "superagent" {
				require.Regexp(t, "^sa-[0-9a-f]{20}$", managed.Sessions.Namespace)
			} else {
				require.Equal(t, tc.namespace, managed.Sessions.Namespace)
			}
			require.Equal(t, tc.namespace, config.Sessions.Namespace)
			require.Equal(t, tc.router, config.Sessions.Router.ExecutionProfile)
			require.Equal(t, filepath.Join(dir, tc.workspace), config.Sessions.Router.Workspace)
			require.Equal(t, tc.issue, config.Sessions.Issue)
			require.Equal(t, []coreserver.TicketTemplate{tc.template}, config.Sessions.Ticket.Templates)
			require.Equal(t, tc.template.Name == "custom", config.Sessions.Ticket.DisableNativeEvents)
			require.NoDirExists(t, config.Sessions.Router.Workspace, "loading configuration must not create the workspace")
		})
	}
	for _, tc := range []struct{ yaml, field string }{
		{"sessions: null\n", "sessions"},
		{"sessions: {router: null}\n", "sessions"},
		{"sessions: {issue: []}\n", "sessions.issue"},
		{"sessions: {ticket: null}\n", "sessions"},
		{"sessions: {ticket: {templates: [null]}}\n", "sessions.ticket.templates"},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			corefixture.WriteFile(t, configPath, tc.yaml)
			_, err := coreserver.LoadConfig(configPath)
			require.ErrorContains(t, err, tc.field)
			_, err = coreserver.LoadSupervisorConfig(configPath, strings.NewReader(tc.yaml), "http://127.0.0.1:24370", filepath.Join(filepath.Dir(configPath), "core"), "")
			require.ErrorContains(t, err, tc.field)
		})
	}
	t.Run("listener is owned by Supervisor", func(t *testing.T) {
		const raw = "listen: 127.0.0.1:0\n"
		corefixture.WriteFile(t, configPath, raw)
		_, err := coreserver.LoadConfig(configPath)
		require.ErrorContains(t, err, "fixed listen port")
		managed, err := coreserver.LoadSupervisorConfig(configPath, strings.NewReader(raw), "http://127.0.0.1:24370", filepath.Join(dir, "core"), "")
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1:0", managed.Listen)
		require.Equal(t, "http://127.0.0.1:24370", managed.ExternalURL)
	})
}
