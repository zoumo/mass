package core_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func mcpListIssuesFixture(t *testing.T, c *roleMCPClient, id string) core.Issue {
	t.Helper()
	listed := mcpWork[model.Page](t, c, "list_issues", map[string]string{"query": id})
	for _, raw := range listed.Items {
		var item core.Issue
		require.NoError(t, json.Unmarshal(raw, &item))
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("Issue %s not listed", id)
	return core.Issue{}
}
