package core_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/pkg/core"
)

func mcpListTopicsFixture(t *testing.T, c *roleMCPClient, id string) core.Topic {
	t.Helper()
	listed := mcpWork[core.Page](t, c, "list_topics", map[string]string{"query": id})
	for _, raw := range listed.Items {
		var item core.Topic
		require.NoError(t, json.Unmarshal(raw, &item))
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("Topic %s not listed", id)
	return core.Topic{}
}
