package github

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

func TestGitHubPendingIdentity(t *testing.T) {
	const repo = "demo/project"
	config := githubConfig{AccountID: "1", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"), Repositories: []githubRepository{{Repository: repo}}}
	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	defer closeDB()
	_, err = store.db.ExecContext(t.Context(), `INSERT INTO github_pending (repository, message_id, payload) VALUES (?, 'first', ?)`, repo, []byte("{}"))
	require.NoError(t, err)
	head, err := store.pendingHead(repo)
	require.NoError(t, err)
	current, err := store.delivery(repo)
	require.NoError(t, err)
	require.Equal(t, 1, current.Backlog)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	for _, tc := range []struct {
		name, source, account, startup, bound, mutation string
	}{
		{"client account", githubSource, "2", "1", "1", ""},
		{"client source", "other", "1", "1", "1", ""},
		{"missing account", githubSource, "", "", "1", ""},
		{"startup", githubSource, "1", "2", "1", ""},
		{"store", githubSource, "1", "1", "2", ""},
		{"owner", githubSource, "1", "1", "1", "UPDATE trigger_identity SET account_id = '2'"},
		{"source", githubSource, "1", "1", "1", "UPDATE trigger_identity SET source = 'other'"},
		{"missing owner", githubSource, "1", "1", "1", "DELETE FROM trigger_identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mutation != "" {
				_, err := store.db.ExecContext(t.Context(), tc.mutation)
				require.NoError(t, err)
				defer func() {
					_, err := store.db.ExecContext(t.Context(), "INSERT OR REPLACE INTO trigger_identity VALUES (1, 'github', '1')")
					require.NoError(t, err)
				}()
			}
			client, err := coreclient.New(server.URL, time.Second, strings.Repeat("x", 32), tc.source, tc.account)
			require.NoError(t, err)
			adapter := githubTrigger{config: config, store: store, core: client}
			adapter.config.AccountID, adapter.store.accountID = tc.startup, tc.bound
			require.Error(t, adapter.deliver(t.Context(), repo, current))
			require.Zero(t, calls.Load())
			remaining, err := store.pendingHead(repo)
			require.NoError(t, err)
			require.Equal(t, head, remaining)
			state, err := store.delivery(repo)
			require.NoError(t, err)
			require.Equal(t, current, state)
		})
	}
	for _, code := range []string{"", "conflict"} {
		require.Error(t, store.finishDelivery("other/project", current, head.sequence, code))
		require.Error(t, store.finishDelivery(repo, current, head.sequence+1, code))
	}
	require.NoError(t, store.finishDelivery(repo, current, head.sequence, "conflict"))
	require.Error(t, store.finishDelivery(repo, current, head.sequence, ""))
	require.Error(t, store.finishDelivery(repo, current, head.sequence, "invalid_argument"))
}

func TestGitHubDeliveryAfterCoreError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		response string
		code     string
		rejected bool
	}{
		{"content conflict", 409, `{"error":{"code":"conflict","retryable":false}}`, "conflict", true},
		{"invalid submission", 400, `{"error":{"code":"invalid_argument","retryable":false}}`, "invalid_argument", true},
		{"bad credential", 401, `{"error":{"code":"unauthorized","retryable":false}}`, "unauthorized", false},
		{"forbidden", 403, `{"error":{"code":"forbidden","retryable":false}}`, "forbidden", false},
		{"retryable conflict", 409, `{"error":{"code":"conflict","retryable":true}}`, "conflict", false},
		{"incomplete conflict", 409, `{"error":{"code":"conflict"}}`, "core_response_unknown", false},
		{"inconsistent response", 503, `{"error":{"code":"conflict","retryable":false}}`, "core_response_unknown", false},
		{"unknown receipt", 200, `{}`, "core_receipt_unknown", false},
		{"outcome unknown", 503, `{"error":{"code":"outcome_unknown","retryable":true}}`, "outcome_unknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo = "demo/project"
			config := githubConfig{AccountID: "account", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"), Repositories: []githubRepository{{Repository: repo}}}
			db, closeSeed, err := triggerdb.Open(t.Context(), config.DatabasePath, githubDatabaseIdentity(config), githubSchema)
			require.NoError(t, err)
			t.Cleanup(closeSeed)
			_, err = db.ExecContext(t.Context(), `INSERT INTO github_repositories (name) VALUES (?)`, repo)
			require.NoError(t, err)
			first := `{"operationId":"first","message":{"sourceMessageId":"first","threadId":"issue","routingPolicy":"router","content":[{"type":"text","text":"changed"}]}}`
			second := `{"operationId":"second","message":{"sourceMessageId":"second","threadId":"issue","routingPolicy":"router","content":[{"type":"text","text":"next"}]}}`
			_, err = db.ExecContext(t.Context(), `INSERT INTO github_pending (repository, message_id, payload) VALUES (?, 'first', ?), (?, 'second', ?)`, repo, []byte(first), repo, []byte(second))
			require.NoError(t, err)

			closeSeed()
			require.NoError(t, triggerdb.CheckDestination(t.Context(), config.DatabasePath, githubDatabaseIdentity(config)))
			store, closeDB, err := openGitHubStore(t.Context(), config)
			require.NoError(t, err)
			t.Cleanup(closeDB)

			requests := make(chan string, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				requests <- string(body)
				if string(body) == first {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.response)
					return
				}
				_, _ = io.WriteString(w, `{"status":"accepted","messageId":"second","threadId":"issue","acceptedAt":"2026-01-01T00:00:00Z"}`)
			}))
			t.Cleanup(server.Close)
			core, err := coreclient.New(server.URL, time.Second, strings.Repeat("x", 32), githubSource, config.AccountID)
			require.NoError(t, err)
			trigger := githubTrigger{config: config, core: core, store: store, log: json.NewEncoder(io.Discard)}
			current, err := store.delivery(repo)
			require.NoError(t, err)
			require.NoError(t, trigger.deliver(t.Context(), repo, current))
			closeDB()
			reopened, closeReopened, err := openGitHubStore(t.Context(), config)
			require.NoError(t, err)
			t.Cleanup(closeReopened)
			current, err = reopened.delivery(repo)
			require.NoError(t, err)
			require.NotEmpty(t, requests)
			require.Equal(t, first, <-requests)
			head, err := reopened.pendingHead(repo)
			names, namesErr := reopened.pendingRepositories()
			require.NoError(t, namesErr)
			if !tc.rejected {
				require.Empty(t, requests)
				require.NoError(t, err)
				require.Equal(t, first, string(head.payload))
				require.Equal(t, []string{repo}, names)
				require.Equal(t, 2, current.Backlog)
				require.Zero(t, current.Accepted)
				require.Equal(t, 1, current.DeliveryFailures)
				require.False(t, current.NextDeliveryAt.IsZero())
				require.Equal(t, tc.code, current.LastDeliveryError)
				return
			}

			require.ErrorIs(t, err, sql.ErrNoRows)
			require.Empty(t, names)
			require.Len(t, requests, 1)
			require.Equal(t, second, <-requests)
			require.Equal(t, uint64(1), current.Accepted)
			require.Equal(t, "second", current.LastReceipt.MessageID)
			require.Zero(t, current.Backlog)
			require.Zero(t, current.DeliveryFailures)
			require.True(t, current.NextDeliveryAt.IsZero())
			var payload []byte
			var reason string
			err = reopened.db.QueryRowContext(t.Context(), `SELECT payload, rejection_code FROM github_pending WHERE repository = ? AND message_id = 'first'`, repo).Scan(&payload, &reason)
			require.NoError(t, err)
			require.Equal(t, first, string(payload))
			require.Equal(t, tc.code, reason)
		})
	}
}
