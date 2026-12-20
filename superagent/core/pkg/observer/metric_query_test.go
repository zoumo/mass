package observer

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMetricQueriesBuildScopedMCPExpression(t *testing.T) {
	queries, err := MetricQueries(url.Values{"metric": {"mcp_rate"}, "groupBy": {"role"}, "role": {"issue"}}, "[30s]")
	require.NoError(t, err)
	require.Len(t, queries, 1)
	require.Contains(t, queries[0].Expression, `service_name="superagent-core"`)
	require.Contains(t, queries[0].Expression, `superagent_role="issue"`)
}

func TestMetricQueriesRejectUnknownFilters(t *testing.T) {
	_, err := MetricQueries(url.Values{"metric": {"cpu"}, "unknown": {"x"}}, "[30s]")
	require.Error(t, err)
}
