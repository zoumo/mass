package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCodeModeToolsContract(t *testing.T) {
	tools := CodeModeTools()
	require.Len(t, tools, 3)
	names := []string{tools[0].Name, tools[1].Name, tools[2].Name}
	require.Equal(t, []string{CodeModeToolSearch, CodeModeToolDescribe, CodeModeToolExecute}, names)

	describeSchema, ok := tools[1].InputSchema.(map[string]any)
	require.True(t, ok)
	require.Equal(t, []string{"tools"}, describeSchema["required"])
	props := describeSchema["properties"].(map[string]any)
	toolsProp := props["tools"].(map[string]any)
	require.Equal(t, "array", toolsProp["type"])
	require.Equal(t, 1, toolsProp["minItems"])
	require.Equal(t, true, toolsProp["uniqueItems"])

	executeSchema, ok := tools[2].InputSchema.(map[string]any)
	require.True(t, ok)
	require.Equal(t, []string{"tool"}, executeSchema["required"])
}

func TestCodeModeCatalogCompleteness(t *testing.T) {
	seen := make(map[string]bool)
	for _, role := range []string{"router", "issue", "ticket"} {
		tools := RoleTools(role)
		require.NotEmpty(t, tools, "role %s must have tools", role)
		for _, tool := range tools {
			entry, ok := roleToolCatalog[tool.Name]
			require.True(t, ok, "tool %s (role %s) missing from roleToolCatalog", tool.Name, role)
			require.NotEmpty(t, entry.summary, "tool %s missing summary", tool.Name)
			require.NotEmpty(t, entry.category, "tool %s missing category", tool.Name)
			require.NotEmpty(t, entry.aliases, "tool %s missing aliases", tool.Name)
			seen[tool.Name] = true
		}
	}
	for name := range roleToolCatalog {
		require.True(t, seen[name], "stale roleToolCatalog entry: %s", name)
	}
}

func TestSearchAndDescribeRoleTools(t *testing.T) {
	t.Run("empty keyword returns all role tools without schemas", func(t *testing.T) {
		for _, role := range []string{"router", "issue", "ticket"} {
			summaries := SearchRoleTools(role, "")
			require.Len(t, summaries, len(RoleTools(role)))
			whitespace := SearchRoleTools(role, "   \t  ")
			require.Equal(t, summaries, whitespace)
			for _, s := range summaries {
				require.NotEmpty(t, s.Name)
				require.NotEmpty(t, s.Summary)
				require.NotEmpty(t, s.Category)
			}
		}
	})

	t.Run("multi-token and alias search", func(t *testing.T) {
		assertContains := func(role, keyword, want string) {
			t.Helper()
			results := SearchRoleTools(role, keyword)
			names := make([]string, len(results))
			for i, r := range results {
				names[i] = r.Name
			}
			require.Contains(t, names, want, "role=%s keyword=%q got=%v", role, keyword, names)
		}
		assertContains("issue", "CRON", "create_scheduled_task")
		assertContains("issue", "timer pause", "update_scheduled_task")
		assertContains("issue", "pr github", "register_pull_requests")
		assertContains("ticket", "PR", "register_pull_requests")
		assertContains("ticket", "reply comment", "reply_issue")
		assertContains("router", "route triage", "route_trigger_messages")
		assertContains("router", "ignore", "ignore_trigger_messages")
		assertContains("issue", "worker spawn", "create_ticket")
		assertContains("issue", "event history", "list_internal_events")

		// Role scoping prevents cross-role discovery.
		require.Empty(t, SearchRoleTools("ticket", "cron"))
		require.Empty(t, SearchRoleTools("router", "create_ticket"))
		require.Empty(t, SearchRoleTools("issue", "route_trigger_messages"))
	})

	t.Run("describe enforces role whitelist", func(t *testing.T) {
		described, ok := DescribeRoleTools("issue", []string{"get_issue", "create_scheduled_task"})
		require.True(t, ok)
		require.Len(t, described, 2)
		require.Equal(t, "get_issue", described[0].Name)
		require.NotEmpty(t, described[0].Description)
		require.NotNil(t, described[0].InputSchema)

		// Cross-role or unknown tool fails the whole batch with zero schema returned.
		described, ok = DescribeRoleTools("ticket", []string{"get_ticket", "create_scheduled_task"})
		require.False(t, ok)
		require.Nil(t, described)

		described, ok = DescribeRoleTools("router", []string{"does_not_exist"})
		require.False(t, ok)
		require.Nil(t, described)
	})
}
