package subcommand

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestObserveReport(t *testing.T) {
	const path = "/apis/core/v1/tickets/ticket%2F1/reports/report%2F1"
	const body = `{"id":"report/1","ticketId":"ticket/1"}`
	requests := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.RequestURI
		if r.RequestURI == path {
			_, _ = fmt.Fprint(w, body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"error":{"code":"not_found","message":"report not found"}}`)
	}))
	t.Cleanup(server.Close)
	run := func(args ...string) (string, error) {
		cmd := New()
		cmd.SetArgs(append([]string{"observe", "--endpoint", server.URL}, args...))
		var out bytes.Buffer
		cmd.SetOut(&out)
		err := cmd.ExecuteContext(t.Context())
		return out.String(), err
	}

	for _, args := range [][]string{
		{"reports"},
		{"reports", "--ticket-id", "ticket/1"},
		{"reports", "report/1"},
		{"reports", " ", "--ticket-id", "ticket/1"},
		{"reports", "report/1", "--ticket-id="},
		{"reports", "report/1", "--ticket-id", "ticket/1", "--limit", "1"},
		{"reports", "report/1", "--ticket-id", "ticket/1", "--cursor", "old"},
		{"--newest", "reports", "report/1", "--ticket-id", "ticket/1"},
	} {
		_, err := run(args...)
		require.Error(t, err, "%v", args)
	}
	out, err := run("reports", "--help")
	require.NoError(t, err)
	require.Contains(t, out, "reports REPORT_ID --ticket-id TICKET_ID")
	require.NotContains(t, out, "--cursor")
	require.NotContains(t, out, "--limit")
	require.NotContains(t, out, "--newest")
	require.Empty(t, requests)

	out, err = run("reports", "report/1", "--ticket-id", "ticket/1")
	require.NoError(t, err)
	require.JSONEq(t, body, out)
	_, err = run("reports", "report/1", "--ticket-id", "other")
	require.ErrorContains(t, err, "report not found")
	require.Len(t, requests, 2)
	require.Equal(t, "GET "+path, <-requests)
	require.Equal(t, "GET /apis/core/v1/tickets/other/reports/report%2F1", <-requests)
}
