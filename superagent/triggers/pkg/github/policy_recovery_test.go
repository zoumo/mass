package github

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGitHubPullRecoveryWaitsForCIBaseline(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	server := newPolicyPullServer(t, repo, now)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	object := githubObjectID{Kind: githubObjectPullKind, Repository: repo, Number: 42}
	watch := githubStreamState{Active: true}
	recovery := &githubPolicyRecovery{StartedAt: now.Add(-time.Minute)}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: object,
		Policy: githubPolicyRecord{
			Kind: object.Kind, Number: object.Number, State: githubPolicyRecovering,
			Admitted: true, EverFollowed: true, Recovery: recovery,
		},
		Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
	})
	require.NoError(t, err)
	pull := githubPullRecord{
		ID:        7042,
		State:     "open",
		Number:    42,
		BaseSHA:   strings.Repeat("d", 40),
		BaseRef:   "main",
		HeadSHA:   strings.Repeat("a", 40),
		HeadRepo:  repo,
		UpdatedAt: now.Add(-time.Hour),
	}
	pullData, err := json.Marshal(pull)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_streams
		(account_id, repository, scope, kind, active, enabled_at)
		VALUES ('1', ?, ?, 'ci', 1, ?)`, repo, githubTrackedPrefix+"42", githubTimeValue(now.Add(-2*time.Hour)))
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_snapshots
		(account_id, repository, scope, object_key, version, updated_at, data)
		VALUES ('1', ?, ?, ?, 0, ?, ?)`,
		repo, githubTrackedPrefix+"42", githubTrackedPull, githubTimeValue(pull.UpdatedAt), pullData)
	require.NoError(t, err)
	trackedScope := githubTrackedPrefix + "42"
	tracked, err := store.stream(repo, trackedScope)
	require.NoError(t, err)
	tracked.Items, err = store.scopeItems(repo, trackedScope)
	require.NoError(t, err)
	insertLegacyPending(t, store, repo, "recovering-pr", "pull", 42)

	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	require.NoError(t, trigger.readBackTrackedPR(ctx, githubRepository{Repository: repo}, trackedScope, tracked))
	recovering, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, githubPolicyRecovering, recovering.Policy.State)
	require.NotNil(t, recovering.Policy.Recovery)
	require.True(t, recovering.Policy.Recovery.CIReady)
	require.True(t, recovering.Policy.Recovery.CompletedAt.IsZero())
	require.True(t, recovering.Stream.NextAttemptAt.IsZero())
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_recovering"))
	require.Zero(t, policyPendingCount(t, store, repo, ""))

	require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	recovered, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, recovered.Policy.State)
	require.NotNil(t, recovered.Policy.Recovery)
	require.False(t, recovered.Policy.Recovery.CompletedAt.IsZero())
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_recovering"))
	require.Zero(t, policyPendingCount(t, store, repo, ""))
}

func newPolicyPullServer(t *testing.T, repo string, updated time.Time) *httptest.Server {
	t.Helper()
	labels := map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, variables := githubDiscussionQuery(t, r)
		switch {
		case strings.Contains(query, "checkSuites("):
			oid, _ := variables["oid"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{
				"object": map[string]any{"oid": oid, "checkSuites": githubDiscussionPage([]any{}, "")},
			}}})
		case strings.Contains(query, "reviewThreads("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest",
				map[string]any{"reviewThreads": githubDiscussionPage([]any{}, "")})})
		case strings.Contains(query, "reviews("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest",
				map[string]any{"reviews": githubDiscussionPage([]any{}, "")})})
		case strings.Contains(query, "comments("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest",
				map[string]any{"comments": githubDiscussionPage([]any{}, "")})})
		case strings.Contains(query, "pullRequest("):
			if !strings.Contains(query, "updatedAt") {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest", map[string]any{
					"state": "OPEN", "labels": labels,
				})})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest", map[string]any{
				"fullDatabaseId": "7042", "number": 42, "title": "Policy pull", "body": "Current body",
				"state": "OPEN", "isDraft": false, "createdAt": updated.Add(-time.Hour), "updatedAt": updated,
				"mergeable": "MERGEABLE", "potentialMergeCommit": nil,
				"baseRefOid": strings.Repeat("d", 40), "baseRefName": "main",
				"headRefOid": strings.Repeat("a", 40), "headRepository": map[string]any{"nameWithOwner": repo},
				"labels": labels,
			})})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}
