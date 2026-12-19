package telemetryquery_test

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/internal/telemetryquery"
)

func TestMetricsQueryRanges(t *testing.T) {
	const expression = `sum by (role) (rate(mcp_calls{service="core"}[5m]))`
	const rangePath = "/proxy%2Fteam/api/v1/query_range"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, rangePath, r.URL.EscapedPath())
		user, pass, ok := r.BasicAuth()
		assert.True(t, ok)
		assert.Equal(t, "metrics-user", user)
		assert.Equal(t, "fixture", pass)
		params := r.URL.Query()
		assert.Len(t, params, 4)
		assert.Equal(t, "100", params.Get("start"))
		assert.Equal(t, "120", params.Get("end"))
		assert.Equal(t, "10", params.Get("step"))
		switch params.Get("query") {
		case expression:
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[
{"metric":{"role":"issue","fixture":"label"},"values":[[100,"0"],[110.25,"2.5"],[120,"NaN"],[null,"9"],[120,"invalid"]]}
]}}`)
		case "empty":
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
		case "failure":
			fmt.Fprint(w, `{"status":"error","error":"upstream fixture error"}`)
		case "oversized":
			fmt.Fprint(w, strings.Repeat(" ", (2<<20)+1))
		default:
			t.Error("unexpected PromQL")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer upstream.Close()
	endpoint, err := url.Parse(upstream.URL + rangePath)
	require.NoError(t, err)
	client := telemetryquery.NewMetricsClient(endpoint, telemetryquery.BasicAuth{Username: "metrics-user", Password: "fixture"})
	defer client.Close()
	results, err := client.QueryRanges(t.Context(), []string{expression, "empty", "failure", "oversized"}, 100, 120, 10)
	require.NoError(t, err)
	require.Len(t, results, 4)
	require.NoError(t, results[0].Err)
	require.Len(t, results[0].Series, 1)
	series := results[0].Series[0]
	require.Equal(t, map[string]string{"role": "issue", "fixture": "label"}, series.Labels)
	require.Len(t, series.Samples, 3)
	require.Equal(t, []telemetryquery.Sample{{UnixSeconds: 100, Value: 0}, {UnixSeconds: 110.25, Value: 2.5}}, series.Samples[:2])
	require.True(t, math.IsNaN(series.Samples[2].Value))
	require.NoError(t, results[1].Err)
	require.NotNil(t, results[1].Series)
	require.Empty(t, results[1].Series)
	require.Error(t, results[2].Err)
	require.Error(t, results[3].Err)
}
