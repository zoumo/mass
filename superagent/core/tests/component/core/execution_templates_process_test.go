package core_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestExecutionTemplateConfig(t *testing.T) {
	f := corefixture.New(t)
	f.ConfigureExecution("wss://mass.example.test/massd/")
	valid, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	config, err := coreserver.LoadConfig(f.Config)
	require.NoError(t, err)
	require.Equal(t, []coreserver.TicketTemplate{
		{Name: "default", ExecutionProfile: corefixture.TicketModel, Description: "Implement changes"},
		{Name: "review", ExecutionProfile: corefixture.ReviewModel, Description: "Review results"},
	}, config.Sessions.Ticket.Templates)

	require.Equal(t, f.Dir, config.Sessions.Router.Workspace)
	require.Equal(t, "superagent", config.Sessions.Namespace)
	coreDir := filepath.Join(f.Dir, "core")
	loadManaged := func(raw string) (coreserver.Config, error) {
		raw = strings.Replace(raw, "dataDir: "+f.Data, "dataDir: "+coreDir, 1)
		raw = strings.Replace(raw, fmt.Sprintf("workspace: %q", f.Dir), fmt.Sprintf("workspace: %q", coreDir), 1)
		return coreserver.LoadSupervisorConfig(f.Config, strings.NewReader(raw), "http://127.0.0.1:24370", coreDir, "")
	}
	managed, err := loadManaged(string(valid))
	require.NoError(t, err)
	require.Equal(t, config.Sessions.Ticket, managed.Sessions.Ticket)
	require.Equal(t, config.Sessions.Issue, managed.Sessions.Issue)
	require.Equal(t, config.Sessions.Router.ExecutionProfile, managed.Sessions.Router.ExecutionProfile)
	require.Equal(t, coreDir, managed.Sessions.Router.Workspace)
	digest := sha256.Sum256([]byte(coreDir))
	require.Equal(t, fmt.Sprintf("sa-%x", digest[:10]), managed.Sessions.Namespace)

	// A stable HTTPS endpoint can point at Core from a different massd host.
	remote := "https://core.example.com"
	override := "externalURL: " + remote + "\n" + string(valid)
	override = strings.Replace(override, "listen: "+config.Listen, "listen: 127.0.0.1:0", 1)
	corefixture.WriteFile(t, f.Config, override)
	config, err = coreserver.LoadConfig(f.Config)
	require.NoError(t, err)
	require.Equal(t, remote, config.ExternalURL)
	require.Equal(t, "127.0.0.1:0", config.Listen)

	_, templates, found := strings.Cut(corefixture.FixtureSessions, "    templates:\n")
	require.True(t, found)
	router := fmt.Sprintf("  router:\n    workspace: %q\n    runtimeRef: agent\n    model: router-model\n    effort: low\n", f.Dir)
	for _, tc := range []struct {
		name, from, to, field string
	}{
		{"null workspace", fmt.Sprintf("    workspace: %q", f.Dir), "    workspace: null", "sessions.router"},
		{"invalid router mapping", router, "  router: false\n", "sessions.router"},
		{"bad runtime name", "  issue:\n    runtimeRef: agent", "  issue:\n    runtimeRef: Invalid/Runtime", "sessions.issue.runtimeRef"},
		{"explicit empty runtime", "  issue:\n    runtimeRef: agent", "  issue:\n    runtimeRef: ''", "sessions.issue.runtimeRef"},
		{"old parent role", "  issue:", "  topic:", "sessions"},
		{"null ticket list", "    templates:\n" + templates, "    templates: null\n", "sessions.ticket"},
		{"empty ticket list", "    templates:\n" + templates, "    templates: []\n", "sessions.ticket.templates"},
		{"missing template name", "      - name: review\n        runtimeRef: agent", "      - runtimeRef: agent", "sessions.ticket.templates[1].name"},
		{"blank template name", "name: review", "name: '   '", "sessions.ticket.templates[1].name"},
		{"duplicate template name", "name: review", "name: default", "sessions.ticket.templates[1].name"},
		{"numeric template name", "name: review", "name: 123", "sessions.ticket.templates[1].name"},
		{"missing template runtime", "name: review\n        runtimeRef: agent", "name: review", "sessions.ticket.templates[1].runtimeRef"},
		{"unknown role field", "model: issue-model", "model: issue-model\n    other: null", "sessions.issue"},
		{"unknown template field", "description: Review results", "description: Review results\n        other: value", "sessions.ticket.templates[1]"},
		{"numeric model", "model: router-model", "model: 123", "sessions.router.model"},
		{"numeric effort", "effort: medium", "effort: 2", "sessions.ticket.templates[0].effort"},
		{"remote cleartext", "sessions:", "externalURL: http://core.example.com\nsessions:", "externalURL"},
		{"embedded credentials", "sessions:", "externalURL: https://user:pass@core.example.com\nsessions:", "externalURL"},
		{"endpoint query", "sessions:", "externalURL: https://core.example.com?token=value\nsessions:", "externalURL"},
		{"endpoint path", "sessions:", "externalURL: https://core.example.com/apis/mcp/issue\nsessions:", "externalURL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Contains(t, string(valid), tc.from)
			raw := strings.Replace(string(valid), tc.from, tc.to, 1)
			corefixture.WriteFile(t, f.Config, raw)
			_, standaloneErr := coreserver.LoadConfig(f.Config)
			_, managedErr := loadManaged(raw)
			for _, err := range []error{standaloneErr, managedErr} {
				var configErr *model.Error
				require.ErrorAs(t, err, &configErr)
				require.Equal(t, "invalid_argument", configErr.Code)
				require.ErrorContains(t, err, tc.field)
			}
		})
	}
	f.Fails("invalid_argument")
}
