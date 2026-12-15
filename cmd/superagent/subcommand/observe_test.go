package subcommand

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestObserveTicketReplies(t *testing.T) {
	const path = "/apis/core/v1/internal-events?ticketId=ticket%2F1"
	const body = `{"items":[{"event_id":"evt","kind":"ticket_reply"}]}`
	requests := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.RequestURI
		if r.RequestURI == path {
			_, _ = fmt.Fprint(w, body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"error":{"code":"not_found","message":"event not found"}}`)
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

	help, err := run("--help")
	require.NoError(t, err)
	require.NotContains(t, help, "reports")
	require.Empty(t, requests)
	out, err := run("internal-events", "--ticket-id", "ticket/1")
	require.NoError(t, err)
	require.JSONEq(t, body, out)
	require.Equal(t, "GET "+path, <-requests)
}
