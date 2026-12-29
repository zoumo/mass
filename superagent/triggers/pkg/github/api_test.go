package github

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGitHubAccountIDRejectsInvalidResponses(t *testing.T) {
	const private = "fixture-private-profile-data"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"unauthorized", http.StatusUnauthorized, private, "github_http_401"},
		{"string ID", http.StatusOK, `{"id":"` + private + `"}`, "github_invalid_user_response"},
		{"zero ID", http.StatusOK, `{"id":0}`, "github_invalid_user_response"},
		{"oversized", http.StatusOK, `{"id":17,"profile":"` + strings.Repeat(private, 4096) + `"}`, "github_user_request_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/user" {
					t.Errorf("unexpected identity request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			api := newGitHubAPI(server.URL, "fixture-token", time.Second)
			account, err := api.accountID(t.Context(), "")
			require.Empty(t, account)
			require.EqualError(t, err, tc.want)
		})
	}
}

func TestGitHubDatabaseIDUsesDecimalJSONString(t *testing.T) {
	const databaseID = 9007199254740993
	wire, err := json.Marshal(githubDatabaseID(databaseID))
	require.NoError(t, err)
	require.Equal(t, `"9007199254740993"`, string(wire))

	var decoded githubDatabaseID
	require.NoError(t, json.Unmarshal(wire, &decoded))
	require.Equal(t, githubDatabaseID(databaseID), decoded)
}
