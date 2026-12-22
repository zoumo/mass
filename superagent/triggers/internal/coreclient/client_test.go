package coreclient

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMatchesIdentity(t *testing.T) {
	client, err := New("http://localhost", time.Second, strings.Repeat("x", 32), "github", "1")
	require.NoError(t, err)
	require.True(t, client.MatchesIdentity("github", "1"))
	require.False(t, client.MatchesIdentity("github", "2"))
	require.False(t, client.MatchesIdentity("other", "1"))
	require.False(t, (&Client{source: "github"}).MatchesIdentity("github", ""))
	require.False(t, (&Client{account: "1"}).MatchesIdentity("", "1"))
	require.False(t, (*Client)(nil).MatchesIdentity("github", "1"))
}

func TestRetryAfter(t *testing.T) {
	for _, header := range []string{"60", time.Now().UTC().Add(time.Minute).Format(http.TimeFormat)} {
		t.Run(header, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", header)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer server.Close()
			client, err := New(server.URL, time.Second, strings.Repeat("x", 32), "github", "1")
			require.NoError(t, err)
			for range 2 {
				result := client.SubmitPayload(t.Context(), nil)
				require.True(t, result.Retry)
				require.Equal(t, "too_many_requests", result.Code)
			}
			require.EqualValues(t, 1, calls.Load())
		})
	}
}
