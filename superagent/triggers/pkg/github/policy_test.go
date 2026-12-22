package github

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shurcooL/githubv4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

func TestGitHubTwoLabelPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    string
		labels  []string
		stateID string
		reason  string
	}{
		{name: "issue follow up", kind: githubObjectIssueKind, labels: []string{githubLabelFollowUp}, stateID: githubPolicyFollow},
		{name: "issue missing follow up", kind: githubObjectIssueKind, labels: []string{"other"}, stateID: githubPolicyBlocked, reason: githubReasonMissingFollowUp},
		{name: "issue needs triage does not matter", kind: githubObjectIssueKind, labels: []string{"mass-agent/needs-triage"}, stateID: githubPolicyBlocked, reason: githubReasonMissingFollowUp},
		{name: "issue needs info does not matter", kind: githubObjectIssueKind, labels: []string{"mass-agent/needs-info"}, stateID: githubPolicyBlocked, reason: githubReasonMissingFollowUp},
		{name: "issue follow up ignores unrelated labels", kind: githubObjectIssueKind, labels: []string{"mass-agent/needs-info", githubLabelFollowUp, "mass-agent/needs-triage"}, stateID: githubPolicyFollow},
		{name: "issue ignore wins", kind: githubObjectIssueKind, labels: []string{githubLabelFollowUp, githubLabelIgnore}, stateID: githubPolicyBlocked, reason: githubReasonIgnore},
		{name: "follow up is case insensitive", kind: githubObjectIssueKind, labels: []string{"MASS-AGENT/FOLLOW-UP"}, stateID: githubPolicyFollow},
		{name: "ignore is case insensitive", kind: githubObjectIssueKind, labels: []string{githubLabelFollowUp, "MASS-AGENT/IGNORE"}, stateID: githubPolicyBlocked, reason: githubReasonIgnore},
		{name: "pull default", kind: githubObjectPullKind, stateID: githubPolicyFollow},
		{name: "pull unrelated labels keep following", kind: githubObjectPullKind, labels: []string{"mass-agent/needs-triage", "mass-agent/needs-info"}, stateID: githubPolicyFollow},
		{name: "pull ignore", kind: githubObjectPullKind, labels: []string{githubLabelIgnore}, stateID: githubPolicyBlocked, reason: githubReasonIgnore},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := evaluateGitHubPolicy(tc.kind, tc.labels)
			require.Equal(t, tc.stateID, result.State)
			require.Equal(t, tc.reason, result.Reason)
		})
	}

	closed, mode := applyGitHubPolicyObservation(nil, githubPolicyObservation{
		Kind: githubObjectIssueKind, Number: 42, Labels: []string{githubLabelFollowUp}, ObjectState: "CLOSED",
	}, "")
	require.Equal(t, githubPolicyModeBlocked, mode)
	require.Equal(t, githubPolicyBlocked, closed.State)
	require.Equal(t, githubReasonIssueClosed, closed.Reason)
}

func TestGitHubPolicyTransitions(t *testing.T) {
	start := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	observe := func(current *githubPolicyRecord, labels []string, state string, at time.Time, readErr string) (githubPolicyRecord, string) {
		next, mode := applyGitHubPolicyObservation(current, githubPolicyObservation{
			Kind: githubObjectIssueKind, Number: 42, Labels: labels, ObjectState: state,
			ReadStartedAt: at, CheckedAt: at,
		}, readErr)
		return next, mode
	}
	first, mode := observe(nil, []string{githubLabelFollowUp}, "OPEN", start, "")
	require.Equal(t, githubPolicyModeAdmit, mode)
	require.False(t, first.Admitted)
	require.False(t, first.EverFollowed)

	first.Admitted = true
	first.EverFollowed = true
	blocked, mode := observe(&first, []string{githubLabelIgnore, githubLabelFollowUp}, "OPEN", start.Add(time.Minute), "")
	require.Equal(t, githubPolicyModeBlocked, mode)
	require.Equal(t, githubPolicyBlocked, blocked.State)
	require.True(t, blocked.Suspended)

	unverified, mode := observe(&blocked, nil, "OPEN", start.Add(2*time.Minute), "github_http_503")
	require.Equal(t, githubPolicyModeUnverified, mode)
	require.Equal(t, githubPolicyUnverified, unverified.State)
	require.Equal(t, githubReasonLabelReadFailed, unverified.Reason)
	require.True(t, unverified.Suspended)

	recovering, mode := observe(&unverified, []string{githubLabelFollowUp}, "OPEN", start.Add(3*time.Minute), "")
	require.Equal(t, githubPolicyModeRecover, mode)
	require.Equal(t, githubPolicyRecovering, recovering.State)
	require.NotNil(t, recovering.Recovery)
	require.False(t, recovering.Suspended)

	recovering.Recovery.CompletedAt = start.Add(4 * time.Minute)
	following, mode := observe(&recovering, []string{githubLabelFollowUp}, "OPEN", start.Add(5*time.Minute), "")
	require.Equal(t, githubPolicyModeFollow, mode)
	require.Equal(t, githubPolicyFollow, following.State)

	closed, mode := observe(&following, []string{githubLabelFollowUp}, "CLOSED", start.Add(6*time.Minute), "")
	require.Equal(t, githubPolicyModeFollow, mode)
	require.Equal(t, githubPolicyFollow, closed.State)
}

func TestGitHubLabelsReadAllPages(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var query struct {
			Query     string
			Variables map[string]any
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&query))
		assert.Contains(t, query.Query, "labels(first:100,after:$cursor)")
		cursor, _ := query.Variables["cursor"].(string)
		nodes := []any{map[string]any{"name": "second"}}
		if cursor == "" {
			nodes = []any{map[string]any{"name": "first"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{
			"issue": map[string]any{"labels": map[string]any{
				"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false},
			}},
		}}})
	}))
	t.Cleanup(server.Close)

	api := newGitHubAPI(server.URL, "fixture", time.Second)
	next := githubv4.String("cursor-1")
	hasNext := true
	first := githubConnection[githubLabel]{
		Nodes: []githubLabel{{Name: "first"}},
		PageInfo: githubPageInfo{
			HasNextPage: &hasNext,
			EndCursor:   &next,
		},
	}
	labels, err := readAllGitHubLabels(t.Context(), api, "demo/project", 42, false, first)
	require.NoError(t, err)
	require.Equal(t, []string{"first", "second"}, []string{labels[0].Name, labels[1].Name})
	require.EqualValues(t, 1, requests.Load())
}

func TestGitHubIssueScanPagesAndExcludesPullRequests(t *testing.T) {
	const repo = "demo/project"
	var cursors []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, variables := githubDiscussionQuery(t, r)
		assert.Contains(t, query, "issues(states:$states,labels:$labels,first:100,after:$cursor)")
		assert.Equal(t, []any{githubLabelFollowUp}, variables["labels"])
		assert.Equal(t, []any{"OPEN"}, variables["states"])
		cursor, _ := variables["cursor"].(string)
		mu.Lock()
		cursors = append(cursors, cursor)
		mu.Unlock()
		var nodes []any
		next := ""
		if cursor == "" {
			nodes = []any{
				policyIssueScanNode(1, "Issue", "OPEN", githubLabelFollowUp),
				policyIssueScanNode(2, "PullRequest", "OPEN", githubLabelFollowUp),
				policyIssueScanNode(3, "Issue", "OPEN", githubLabelFollowUp, "mass-agent/needs-triage"),
				policyIssueScanNode(5, "Issue", "OPEN", githubLabelFollowUp, githubLabelIgnore),
			}
			next = "page-2"
		} else {
			assert.Equal(t, "page-2", cursor)
			nodes = []any{policyIssueScanNode(4, "Issue", "OPEN", githubLabelFollowUp)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{
			"issues": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": next != "", "endCursor": next}},
		}}})
	}))
	t.Cleanup(server.Close)

	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(closeDB)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	require.NoError(t, trigger.pollIssueScans(t.Context()))
	scanStream, err := store.stream(repo, githubIssueScanScope)
	require.NoError(t, err)
	require.Empty(t, scanStream.LastError)
	require.Equal(t, []string{"", "page-2"}, cursors)

	for _, number := range []int{1, 3, 4} {
		state, err := store.loadGitHubObject(repo, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: number})
		require.NoError(t, err)
		require.True(t, state.Exists)
		require.Equal(t, githubPolicyFollow, state.Policy.State)
		require.False(t, state.Policy.Admitted)
	}
	blocked, err := store.loadGitHubObject(repo, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 5})
	require.NoError(t, err)
	require.Equal(t, githubPolicyBlocked, blocked.Policy.State)
	require.Equal(t, githubReasonIgnore, blocked.Policy.Reason)
	pull, err := store.loadGitHubObject(repo, githubObjectID{Kind: githubObjectPullKind, Repository: repo, Number: 2})
	require.NoError(t, err)
	require.False(t, pull.Exists)
}

func TestGitHubIssueScanPreservesObjectReadbackSchedule(t *testing.T) {
	const repo = "demo/project"
	now := time.Now().UTC().Truncate(time.Second)
	server := newPolicyIssueSetServer(t, map[int]*policyIssueState{
		42: {labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour)},
	})
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	due := now.Add(-time.Minute)
	watch := githubStreamState{Active: true, NextAttemptAt: due, LastSuccessAt: now.Add(-time.Hour)}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: object,
		Policy: githubPolicyRecord{
			Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
			Admitted: true, EverFollowed: true,
		},
		Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
	})
	require.NoError(t, err)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	require.NoError(t, trigger.pollIssueScans(t.Context()))
	state, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, due, state.Stream.NextAttemptAt)
}

func policyIssueNode(number int, typename, state string, labels ...string) map[string]any {
	nodes := make([]any, 0, len(labels))
	for _, label := range labels {
		nodes = append(nodes, map[string]any{"name": label})
	}
	return map[string]any{
		"fullDatabaseId": strconv.Itoa(1000 + number), "number": number, "title": fmt.Sprintf("Issue %d", number),
		"body": "body", "state": state, "createdAt": time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		"updatedAt": time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), "__typename": typename,
		"labels": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}},
	}
}

func policyIssueScanNode(number int, typename, state string, labels ...string) map[string]any {
	node := policyIssueNode(number, typename, state, labels...)
	delete(node, "title")
	delete(node, "body")
	return node
}

type policyIssueState struct {
	mu       sync.Mutex
	labels   []string
	state    string
	comments []policyIssueComment
	fail     bool
	sequence int
	updated  time.Time
}

type policyIssueComment struct {
	id        int
	body      string
	createdAt time.Time
	updatedAt time.Time
}

func (s *policyIssueState) set(labels []string, state string, fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.labels = append([]string(nil), labels...)
	s.state = state
	s.fail = fail
}

func (s *policyIssueState) addComment(body string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sequence++
	s.comments = append(s.comments, policyIssueComment{id: 700 + s.sequence, body: body, createdAt: at, updatedAt: at})
	s.updated = at
}

func (s *policyIssueState) editComment(id int, body string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.comments {
		if s.comments[i].id == id {
			s.comments[i].body = body
			s.comments[i].updatedAt = at
			s.updated = at
			return
		}
	}
}

func (s *policyIssueState) touch(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updated = at
}

func (s *policyIssueState) snapshot() ([]string, string, bool, []policyIssueComment, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.labels...), s.state, s.fail, append([]policyIssueComment(nil), s.comments...), s.updated
}

func newPolicyIssueServer(t *testing.T, issue *policyIssueState) *httptest.Server {
	return newPolicyIssueSetServer(t, map[int]*policyIssueState{42: issue})
}

func newPolicyIssueSetServer(t *testing.T, issues map[int]*policyIssueState) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, variables := githubDiscussionQuery(t, r)
		if strings.Contains(query, "issues(") {
			labelFilter, _ := variables["labels"].([]any)
			nodes := make([]any, 0, len(issues))
			numbers := make([]int, 0, len(issues))
			for number := range issues {
				numbers = append(numbers, number)
			}
			sort.Ints(numbers)
			for _, number := range numbers {
				labels, state, fail, _, updated := issues[number].snapshot()
				if fail || state != "OPEN" || !containsGitHubLabel(labels, githubLabelFollowUp) ||
					len(labelFilter) != 0 && !containsInterface(labelFilter, githubLabelFollowUp) {
					continue
				}
				node := policyIssueScanNode(number, "Issue", state, labels...)
				node["createdAt"] = updated.Add(-time.Hour)
				node["updatedAt"] = updated
				nodes = append(nodes, node)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{
				"issues": githubDiscussionPage(nodes, ""),
			}}})
			return
		}
		number, _ := variables["number"].(float64)
		if number == 0 {
			number = 42
		}
		issue := issues[int(number)]
		if issue == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		labels, state, fail, comments, updated := issue.snapshot()
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.Contains(query, "comments(") {
			nodes := make([]any, 0, len(comments))
			for _, comment := range comments {
				nodes = append(nodes, map[string]any{
					"fullDatabaseId": strconv.Itoa(comment.id), "body": comment.body,
					"url":       fmt.Sprintf("https://github.com/demo/project/issues/%d#issuecomment-%d", int(number), comment.id),
					"createdAt": comment.createdAt, "updatedAt": comment.updatedAt,
					"author": map[string]any{"login": "reader", "__typename": "User", "databaseId": 2},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{
				"issue": map[string]any{"comments": githubDiscussionPage(nodes, "")},
			}}})
			return
		}
		labelNodes := make([]any, 0, len(labels))
		for _, label := range labels {
			labelNodes = append(labelNodes, map[string]any{"name": label})
		}
		labelConnection := map[string]any{"nodes": labelNodes, "pageInfo": map[string]any{"hasNextPage": false}}
		if !strings.Contains(query, "updatedAt") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("issue", map[string]any{
				"state": state, "labels": labelConnection,
			})})
			return
		}
		issueFields := map[string]any{
			"fullDatabaseId": strconv.Itoa(2000 + int(number)), "number": int(number), "title": "Policy issue",
			"body": "Current body", "state": state, "createdAt": updated.Add(-time.Hour), "updatedAt": updated,
			"labels": labelConnection,
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("issue", issueFields)})
	}))
	t.Cleanup(server.Close)
	return server
}

func newPolicyPagedIssueServer(t *testing.T, issue *policyIssueState, failOnce string) (*httptest.Server, func() []string) {
	t.Helper()
	var failed atomic.Bool
	var mu sync.Mutex
	var cursors []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, variables := githubDiscussionQuery(t, r)
		if strings.Contains(query, "comments(") {
			cursor, _ := variables["cursor"].(string)
			mu.Lock()
			cursors = append(cursors, cursor)
			mu.Unlock()
			if failOnce != "" && cursor == failOnce && failed.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			page := 0
			if cursor != "" {
				var err error
				page, err = strconv.Atoi(cursor)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			_, _, _, comments, _ := issue.snapshot()
			var nodes []any
			next := ""
			if page < len(comments) {
				comment := comments[page]
				nodes = append(nodes, map[string]any{
					"fullDatabaseId": strconv.Itoa(comment.id), "body": comment.body,
					"url":       fmt.Sprintf("https://github.com/demo/project/issues/42#issuecomment-%d", comment.id),
					"createdAt": comment.createdAt, "updatedAt": comment.updatedAt,
					"author": map[string]any{"login": "reader", "__typename": "User", "databaseId": 2},
				})
				if page+1 < len(comments) {
					next = strconv.Itoa(page + 1)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{
				"issue": map[string]any{"comments": githubDiscussionPage(nodes, next)},
			}}})
			return
		}
		labels, state, _, _, updated := issue.snapshot()
		labelNodes := make([]any, 0, len(labels))
		for _, label := range labels {
			labelNodes = append(labelNodes, map[string]any{"name": label})
		}
		labelConnection := map[string]any{"nodes": labelNodes, "pageInfo": map[string]any{"hasNextPage": false}}
		issueFields := map[string]any{
			"fullDatabaseId": "2042", "number": 42, "title": "Policy issue",
			"body": "Current body", "state": state, "createdAt": updated.Add(-time.Hour), "updatedAt": updated,
			"labels": labelConnection,
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("issue", issueFields)})
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), cursors...)
	}
}

func containsGitHubLabel(labels []string, expected string) bool {
	for _, label := range labels {
		if strings.EqualFold(label, expected) {
			return true
		}
	}
	return false
}

func containsInterface(values []any, expected string) bool {
	for _, value := range values {
		if label, ok := value.(string); ok && strings.EqualFold(label, expected) {
			return true
		}
	}
	return false
}

func TestGitHubIssueAdmissionBlockAndRecovery(t *testing.T) {
	const repo = "demo/project"
	now := time.Now().UTC().Truncate(time.Second)
	issue := &policyIssueState{labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour)}
	issue.addComment("historical one", issue.updated.Add(-2*time.Hour))
	issue.addComment("historical two", issue.updated.Add(-time.Hour))
	server := newPolicyIssueServer(t, issue)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(closeDB)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	started := time.Now().UTC()
	err = trigger.observeGitHubObjectPolicy(githubRepository{Repository: repo}, object,
		[]string{githubLabelFollowUp}, "OPEN", started, started)
	require.NoError(t, err)
	require.NoError(t, trigger.readBackObject(t.Context(), githubRepository{Repository: repo}, object.scope(), githubStreamState{}))

	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	submission := policyFirstPending(t, store, repo, "")
	owner, ok := githubQueuedObject(repo, policyFirstPendingPayload(t, store, repo, ""))
	require.True(t, ok)
	require.Equal(t, object, owner)
	require.Equal(t, "opened", policySubmissionMeta(t, submission)["observation"])
	require.Contains(t, policySubmissionText(submission), "historical one")
	require.NoError(t, trigger.readBackObject(t.Context(), githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))

	issue.set([]string{githubLabelIgnore, githubLabelFollowUp}, "OPEN", false)
	require.NoError(t, trigger.readBackObject(t.Context(), githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	require.Zero(t, policyPendingCount(t, store, repo, ""))
	require.Equal(t, 1, policyPendingCount(t, store, repo, githubObjectRejectCode(githubPolicyRecord{Reason: githubReasonIgnore})))
	blocked, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, githubPolicyBlocked, blocked.Policy.State)
	require.Equal(t, githubReasonIgnore, blocked.Policy.Reason)
	require.True(t, blocked.Policy.Suspended)

	issue.set([]string{githubLabelFollowUp}, "OPEN", false)
	issue.addComment("comment while blocked", now)
	require.NoError(t, trigger.readBackObject(t.Context(), githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	require.Zero(t, policyPendingCount(t, store, repo, ""))
	recovered, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, recovered.Policy.State)
	require.NotNil(t, recovered.Policy.Recovery)
	require.False(t, recovered.Policy.Recovery.CompletedAt.IsZero())
	completedAt := recovered.Policy.Recovery.CompletedAt

	issue.addComment("comment after recovery", completedAt.Add(time.Second))
	require.NoError(t, trigger.readBackObject(t.Context(), githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	recoveredSubmission := policyFirstPending(t, store, repo, "")
	require.Equal(t, "comment_created", policySubmissionMeta(t, recoveredSubmission)["observation"])
	require.Contains(t, policySubmissionText(recoveredSubmission), "comment after recovery")
	require.NotContains(t, policySubmissionText(recoveredSubmission), "comment while blocked")
	require.NotContains(t, policySubmissionText(recoveredSubmission), "historical one")

	issue.set([]string{githubLabelFollowUp}, "OPEN", true)
	require.NoError(t, trigger.readBackObject(t.Context(), githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	unverified, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, githubPolicyUnverified, unverified.Policy.State)
	require.Equal(t, githubReasonLabelReadFailed, unverified.Policy.Reason)
	require.NotNil(t, unverified.Policy.Recovery)
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
}

func TestGitHubIssueRecoveryDetectsSameSecondChanges(t *testing.T) {
	const repo = "demo/project"
	for _, tc := range []struct {
		name   string
		change func(*policyIssueState, time.Time)
		body   string
		kind   string
	}{
		{
			name: "new comment",
			change: func(issue *policyIssueState, at time.Time) {
				issue.addComment("same second comment", at)
			},
			body: "same second comment",
			kind: "comment_created",
		},
		{
			name: "edited comment",
			change: func(issue *policyIssueState, at time.Time) {
				issue.editComment(701, "same second edit", at)
			},
			body: "same second edit",
			kind: "comment_edited",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			issue := &policyIssueState{
				labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour),
			}
			issue.addComment("baseline comment", now.Add(-time.Hour))
			server := newPolicyIssueServer(t, issue)
			config := githubConfig{
				AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
				Repositories: []githubRepository{{Repository: repo}},
			}
			store, closeStore, err := openGitHubStore(ctx, config)
			require.NoError(t, err)
			t.Cleanup(closeStore)
			object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
			watch := githubStreamState{Active: true}
			err = store.commitGitHubObject(githubObjectCommit{
				Repository: githubRepository{Repository: repo}, Object: object,
				Policy: githubPolicyRecord{
					Kind: object.Kind, Number: object.Number, State: githubPolicyRecovering,
					Admitted: true, EverFollowed: true,
					Recovery: &githubPolicyRecovery{StartedAt: now.Add(-time.Minute)},
				},
				Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
			})
			require.NoError(t, err)
			trigger := githubTrigger{
				config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
				interval: time.Minute, log: json.NewEncoder(io.Discard),
			}
			require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
			recovered, err := store.loadGitHubObject(repo, object)
			require.NoError(t, err)
			require.Equal(t, githubPolicyFollow, recovered.Policy.State)
			require.NotNil(t, recovered.Policy.Recovery)
			completedAt := recovered.Policy.Recovery.CompletedAt
			require.False(t, completedAt.IsZero())

			tc.change(issue, completedAt.Truncate(time.Second))
			require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
			require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
			require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
			submission := policyFirstPending(t, store, repo, "")
			require.Equal(t, tc.kind, policySubmissionMeta(t, submission)["observation"])
			require.Contains(t, policySubmissionText(submission), tc.body)
		})
	}
}

func TestGitHubIssueRecoveryRebuildsAfterPaginationFailure(t *testing.T) {
	const repo = "demo/project"
	for _, entry := range []string{"object", "notification"} {
		t.Run(entry, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			issue := &policyIssueState{
				labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour),
			}
			issue.addComment("first page original", now.Add(-2*time.Hour))
			issue.addComment("second page", now.Add(-time.Hour))
			server, readCursors := newPolicyPagedIssueServer(t, issue, "1")
			config := githubConfig{
				AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
				Repositories: []githubRepository{{Repository: repo}},
			}
			store, closeStore, err := openGitHubStore(ctx, config)
			require.NoError(t, err)
			t.Cleanup(closeStore)
			object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
			watch := githubStreamState{Active: true}
			err = store.commitGitHubObject(githubObjectCommit{
				Repository: githubRepository{Repository: repo}, Object: object,
				Policy: githubPolicyRecord{
					Kind: object.Kind, Number: object.Number, State: githubPolicyRecovering,
					Admitted: true, EverFollowed: true, Labels: []string{githubLabelFollowUp},
					Recovery: &githubPolicyRecovery{StartedAt: now.Add(-time.Minute)},
				},
				Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
			})
			require.NoError(t, err)
			trigger := githubTrigger{
				config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
				interval: time.Minute, log: json.NewEncoder(io.Discard),
			}
			read := func() {
				t.Helper()
				if entry == "object" {
					require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
					return
				}
				notice := githubNotice{ID: "7", Number: 42, UpdatedAt: now.Add(-10 * time.Minute)}
				scope := saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
				require.NoError(t, trigger.readBack(ctx, githubRepository{Repository: repo}, scope))
			}

			read()
			issue.editComment(701, "edited before recovery", now.Add(-30*time.Minute))
			read()
			require.Equal(t, []string{"", "1", "", "1"}, readCursors(), "retry resumed the failed scan instead of rebuilding it")
			recovered, err := store.loadGitHubObject(repo, object)
			require.NoError(t, err)
			require.Equal(t, githubPolicyFollow, recovered.Policy.State)

			require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
			require.Zero(t, policyPendingCount(t, store, repo, ""))
		})
	}
}

func TestGitHubIssueRecoveryResumesPaginationAfterBudgetYield(t *testing.T) {
	const repo = "demo/project"
	for _, entry := range []string{"object", "notification"} {
		t.Run(entry, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			issue := &policyIssueState{
				labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour),
			}
			for i := range 9 {
				issue.addComment(fmt.Sprintf("comment %d", i), now.Add(-time.Hour).Add(time.Duration(i)*time.Second))
			}
			server, readCursors := newPolicyPagedIssueServer(t, issue, "")
			config := githubConfig{
				AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
				Repositories: []githubRepository{{Repository: repo}},
			}
			store, closeStore, err := openGitHubStore(ctx, config)
			require.NoError(t, err)
			t.Cleanup(closeStore)
			object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
			watch := githubStreamState{Active: true}
			err = store.commitGitHubObject(githubObjectCommit{
				Repository: githubRepository{Repository: repo}, Object: object,
				Policy: githubPolicyRecord{
					Kind: object.Kind, Number: object.Number, State: githubPolicyRecovering,
					Admitted: true, EverFollowed: true, Labels: []string{githubLabelFollowUp},
					Recovery: &githubPolicyRecovery{StartedAt: now.Add(-time.Minute)},
				},
				Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
			})
			require.NoError(t, err)
			trigger := githubTrigger{
				config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
				interval: time.Minute, log: json.NewEncoder(io.Discard),
			}
			read := func() {
				t.Helper()
				if entry == "object" {
					require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
					return
				}
				notice := githubNotice{ID: "7", Number: 42, UpdatedAt: now.Add(-10 * time.Minute)}
				scope := saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
				require.NoError(t, trigger.readBack(ctx, githubRepository{Repository: repo}, scope))
			}

			read()
			require.Equal(t, []string{"", "1", "2", "3", "4", "5", "6"}, readCursors())
			recovering, err := store.loadGitHubObject(repo, object)
			require.NoError(t, err)
			require.Equal(t, githubPolicyRecovering, recovering.Policy.State)

			read()
			require.Equal(t, []string{"", "1", "2", "3", "4", "5", "6", "7", "8"}, readCursors())
			recovered, err := store.loadGitHubObject(repo, object)
			require.NoError(t, err)
			require.Equal(t, githubPolicyFollow, recovered.Policy.State)
			require.Zero(t, policyPendingCount(t, store, repo, ""))
		})
	}
}

func TestGitHubDeliveryReadFailureIsIsolatedByObject(t *testing.T) {
	const repo = "demo/project"
	var githubRequests atomic.Int32
	var coreRequests atomic.Int32
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		githubRequests.Add(1)
		query, variables := githubDiscussionQuery(t, r)
		number, _ := variables["number"].(float64)
		if strings.Contains(query, "issue(number:") && int(number) == 10 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("issue", map[string]any{
			"state": "OPEN",
			"labels": map[string]any{
				"nodes":    []any{map[string]any{"name": githubLabelFollowUp}},
				"pageInfo": map[string]any{"hasNextPage": false},
			},
		})})
	}))
	t.Cleanup(githubServer.Close)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coreRequests.Add(1)
		var payload struct {
			Message struct {
				SourceMessageID string `json:"sourceMessageId"`
				ThreadID        string `json:"threadId"`
			} `json:"message"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "accepted", "messageId": payload.Message.SourceMessageID,
			"threadId": payload.Message.ThreadID, "acceptedAt": "2026-12-22T00:00:00Z",
		})
	}))
	t.Cleanup(core.Close)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(closeDB)
	client, err := coreclient.New(core.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	trigger := githubTrigger{
		config: config, store: store, core: client, api: newGitHubAPI(githubServer.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	for _, number := range []int{10, 11} {
		object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: number}
		watch := githubStreamState{Active: true}
		err = store.commitGitHubObject(githubObjectCommit{
			Repository: githubRepository{Repository: repo}, Object: object,
			Policy: githubPolicyRecord{
				Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
				Admitted: true, EverFollowed: true,
			},
			Watch: &watch, EnabledAt: time.Now().UTC().Add(-time.Hour),
		})
		require.NoError(t, err)
		payload, err := policyPayload(repo, number, fmt.Sprintf("message-%d", number))
		require.NoError(t, err)
		_, err = store.db.ExecContext(t.Context(), `INSERT INTO github_pending (account_id, repository, message_id, payload)
			VALUES ('1', ?, ?, ?)`, repo, fmt.Sprintf("message-%d", number), payload)
		require.NoError(t, err)
	}
	require.NoError(t, trigger.deliver(t.Context(), repo, githubDeliveryState{Backlog: 2}))
	require.EqualValues(t, 1, coreRequests.Load())
	require.Positive(t, githubRequests.Load())
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	unverified, err := store.loadGitHubObject(repo, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 10})
	require.NoError(t, err)
	require.Equal(t, githubPolicyUnverified, unverified.Policy.State)
	require.Equal(t, githubReasonLabelReadFailed, unverified.Policy.Reason)
	status, err := store.readStatus(t.Context())
	require.NoError(t, err)
	require.Equal(t, githubPolicyUnverified, status.Repositories[repo].Objects["issue/10"].State)
	require.NotEmpty(t, status.Repositories[repo].Objects["issue/10"].LastError)
	require.NotEmpty(t, status.Repositories[repo].Objects["issue/11"].InFlight)

	_, err = store.db.ExecContext(t.Context(), `UPDATE github_streams SET next_attempt_at = 0
		WHERE account_id = '1' AND repository = ? AND scope = 'object/issue/10'`, repo)
	require.NoError(t, err)
	issue10 := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 10}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: issue10, ExpectedPolicy: unverified.Policy.Revision,
		Policy: githubPolicyRecord{
			Kind: issue10.Kind, Number: issue10.Number, State: githubPolicyFollow,
			Admitted: true, EverFollowed: true, Labels: []string{githubLabelFollowUp},
		},
	})
	require.NoError(t, err)
}

func TestGitHubLabelFilterDeliveryPreservesAllowedFIFO(t *testing.T) {
	const repo = "demo/project"
	now := time.Now().UTC().Truncate(time.Second)
	githubServer := newPolicyIssueSetServer(t, map[int]*policyIssueState{
		1: {labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour)},
		2: {labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour)},
	})
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(closeDB)
	for _, number := range []int{1, 2} {
		object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: number}
		watch := githubStreamState{Active: true}
		err = store.commitGitHubObject(githubObjectCommit{
			Repository: githubRepository{Repository: repo}, Object: object,
			Policy: githubPolicyRecord{
				Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
				Admitted: true, EverFollowed: true, Labels: []string{githubLabelFollowUp},
			},
			Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
		})
		require.NoError(t, err)
	}
	insertLegacyPending(t, store, repo, "first-1", "issues", 1)
	insertLegacyPending(t, store, repo, "second-1", "issues", 1)
	insertLegacyPending(t, store, repo, "third-2", "issues", 2)
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	trigger := githubTrigger{
		config: config, store: store, core: core,
		api: newGitHubAPI(githubServer.URL, "fixture", time.Second), interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(t.Context(), repo, delivery))
	require.Equal(t, []string{"first-1", "second-1", "third-2"}, recorder.submitted())
}

func TestGitHubPolicyMigrationReusesSnapshots(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "github.sqlite")
	db, closeDB, err := triggerdb.Open(ctx, path, githubDatabaseIdentity(), githubSchema)
	require.NoError(t, err)
	tablesBefore := policySQLiteTables(t, db)
	_, err = db.ExecContext(ctx, `INSERT INTO github_rate_limit (account_id, pause_until) VALUES ('1', 0)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO github_repositories (account_id, name) VALUES ('1', ?)`, repo)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO github_streams (account_id, repository, scope, kind, active, enabled_at)
		VALUES ('1', ?, 'notification/7', 'discussion', 1, 1)`, repo)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO github_snapshots
		(account_id, repository, scope, object_key, version, updated_at, data)
		VALUES ('1', ?, 'notification/7', 'notification', 0, 10, ?)`,
		repo, []byte(`{"id":"7","updatedAt":"2026-12-20T00:00:00Z","number":42}`))
	require.NoError(t, err)
	closeDB()

	config := githubConfig{AccountID: "1", LabelFilterEnabled: true, DatabasePath: path, Repositories: []githubRepository{{Repository: repo}}}
	firstOpen, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	firstObject := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	firstState, err := firstOpen.loadGitHubObject(repo, firstObject)
	require.NoError(t, err)
	require.True(t, firstState.Exists)
	require.True(t, firstState.PolicyPresent)
	require.True(t, firstState.Policy.Legacy)
	require.True(t, firstState.Policy.BaselineNeeded)
	closeStore()

	reopened, closeReopened, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	defer closeReopened()
	tablesAfter := policySQLiteTables(t, reopened.db)
	require.Contains(t, tablesAfter, "github_snapshots")
	require.NotContains(t, tablesAfter, "github_object_policies")

	object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	state, err := reopened.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.True(t, state.Exists)
	require.True(t, state.PolicyPresent)
	require.True(t, state.Policy.Legacy)
	require.True(t, state.Policy.BaselineNeeded)
	require.True(t, state.Policy.Admitted)
	var markerCount, policyCount int
	require.NoError(t, reopened.db.QueryRowContext(ctx, `SELECT count(*) FROM github_snapshots
		WHERE account_id = '1' AND repository = '@account' AND scope = 'policy' AND object_key = 'migration'`).Scan(&markerCount))
	require.NoError(t, reopened.db.QueryRowContext(ctx, `SELECT count(*) FROM github_snapshots
		WHERE account_id = '1' AND repository = ? AND scope = ? AND object_key = 'policy'`, repo, object.scope()).Scan(&policyCount))
	require.Equal(t, 1, markerCount)
	require.Equal(t, 1, policyCount)
	require.Equal(t, tablesBefore, tablesAfter)
}

func policySQLiteTables(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT name FROM sqlite_schema
		WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	require.NoError(t, err)
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		tables = append(tables, name)
	}
	require.NoError(t, rows.Err())
	return tables
}

func policyPendingCount(t *testing.T, store githubStore, repo, rejection string) int {
	t.Helper()
	var count int
	query := `SELECT count(*) FROM github_pending WHERE account_id = '1' AND repository = ? AND rejection_code = ?`
	require.NoError(t, store.db.QueryRowContext(t.Context(), query, repo, rejection).Scan(&count))
	return count
}

func policyFirstPending(t *testing.T, store githubStore, repo, rejection string) coreclient.TriggerSubmission {
	t.Helper()
	raw := policyFirstPendingPayload(t, store, repo, rejection)
	var submission coreclient.TriggerSubmission
	require.NoError(t, json.Unmarshal(raw, &submission))
	return submission
}

func policyFirstPendingPayload(t *testing.T, store githubStore, repo, rejection string) []byte {
	t.Helper()
	var raw []byte
	require.NoError(t, store.db.QueryRowContext(t.Context(), `SELECT payload FROM github_pending
		WHERE account_id = '1' AND repository = ? AND rejection_code = ? ORDER BY sequence LIMIT 1`, repo, rejection).Scan(&raw))
	return raw
}

func policySubmissionMeta(t *testing.T, submission coreclient.TriggerSubmission) map[string]any {
	t.Helper()
	var meta map[string]any
	require.NoError(t, json.Unmarshal(submission.Message.Meta, &meta))
	return meta
}

func policySubmissionText(submission coreclient.TriggerSubmission) string {
	var parts []string
	for _, block := range submission.Message.Content {
		if block.Text != nil {
			parts = append(parts, block.Text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func policyPayload(repo string, number int, id string) ([]byte, error) {
	return policyObjectPayload(repo, "issues", number, id)
}

func policyObjectPayload(repo, collection string, number int, id string) ([]byte, error) {
	return json.Marshal(coreclient.TriggerSubmission{
		OperationID: id,
		Message: coreclient.TriggerMessage{
			RoutingPolicy: "router", SourceMessageID: id,
			ThreadID: fmt.Sprintf("https://github.com/%s/%s/%d", repo, collection, number),
			Content:  []events.ContentBlock{events.Text(id)},
		},
	})
}

func policyQueuedPayload(t *testing.T, id, threadID string, meta map[string]any, target *githubReplyTarget) []byte {
	t.Helper()
	var rawMeta json.RawMessage
	if meta != nil {
		var err error
		rawMeta, err = json.Marshal(meta)
		require.NoError(t, err)
	}
	var rawTarget json.RawMessage
	if target != nil {
		var err error
		rawTarget, err = json.Marshal(target)
		require.NoError(t, err)
	}
	payload, err := json.Marshal(coreclient.TriggerSubmission{
		OperationID: id,
		Message: coreclient.TriggerMessage{
			RoutingPolicy: "router", SourceMessageID: id, ThreadID: threadID,
			Content: []events.ContentBlock{events.Text(id)}, Meta: rawMeta,
		},
		ReplyTarget: rawTarget,
	})
	require.NoError(t, err)
	return payload
}

func policySnapshotItem(key string, data []byte) githubObservation {
	return githubObservation{Key: key, Data: data, UpdatedAt: time.Now().UTC()}
}

func TestGitHubObjectSettlementKeepsSnapshotsAndOtherObjects(t *testing.T) {
	const repo = "demo/project"
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(closeDB)
	first := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 1}
	second := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 2}
	for _, object := range []githubObjectID{first, second} {
		watch := githubStreamState{Active: true}
		err = store.commitGitHubObject(githubObjectCommit{
			Repository: githubRepository{Repository: repo}, Object: object,
			Policy: githubPolicyRecord{
				Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
				Admitted: true, EverFollowed: true,
			},
			Watch: &watch,
			Scopes: []githubObjectScopeWrite{{
				Repository: repo, Scope: object.scope(), Stream: watch,
				Observations: []githubObservation{policySnapshotItem("object", []byte(`{}`))},
			}},
		})
		require.NoError(t, err)
		payload, err := policyPayload(repo, object.Number, fmt.Sprintf("old-%d", object.Number))
		require.NoError(t, err)
		owner, ok := githubQueuedObject(repo, payload)
		require.True(t, ok)
		require.Equal(t, object, owner)
		_, err = store.db.ExecContext(t.Context(), `INSERT INTO github_pending (account_id, repository, message_id, payload)
			VALUES ('1', ?, ?, ?)`, repo, fmt.Sprintf("old-%d", object.Number), payload)
		require.NoError(t, err)
	}
	err = triggerdb.Transaction(store.db, func(tx *sql.Tx) error {
		_, err := store.settleGitHubObjectPendingTx(t.Context(), tx, repo, first, "github_ignore")
		return err
	})
	require.NoError(t, err)
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_ignore"))
	var snapshotCount int
	require.NoError(t, store.db.QueryRowContext(t.Context(), `SELECT count(*) FROM github_snapshots
		WHERE account_id = '1' AND repository = ? AND scope = ? AND object_key = 'object'`, repo, first.scope()).Scan(&snapshotCount))
	require.Equal(t, 1, snapshotCount)
	secondPolicy, err := store.loadGitHubObject(repo, second)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, secondPolicy.Policy.State)
}

func TestGitHubQueuedObjectRejectsConflictingMetadata(t *testing.T) {
	submission := func(threadID, objectType string, number int) []byte {
		t.Helper()
		meta, err := json.Marshal(map[string]any{"objectType": objectType, "number": number})
		require.NoError(t, err)
		payload, err := json.Marshal(coreclient.TriggerSubmission{Message: coreclient.TriggerMessage{
			ThreadID: threadID, Meta: meta,
		}})
		require.NoError(t, err)
		return payload
	}
	const repo = "demo/project"
	issueThread := "https://github.com/demo/project/issues/42"
	_, ok := githubQueuedObject(repo, submission(issueThread, "issue", 43))
	require.False(t, ok)
	_, ok = githubQueuedObject(repo, submission(issueThread, "pull_request", 42))
	require.False(t, ok)
	object, ok := githubQueuedObject(repo, submission(issueThread, "issue", 42))
	require.True(t, ok)
	require.Equal(t, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}, object)
	object, ok = githubQueuedObject(repo,
		submission("https://github.com/demo/project/issues/42?notification_referrer_id=1", "issue", 42))
	require.True(t, ok)
	require.Equal(t, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}, object)
}

func TestGitHubQueuedObjectResolvesCommentEvidence(t *testing.T) {
	const repo = "demo/project"
	pullThread := githubObjectURL(repo, "pull", 30)
	issueThread := githubObjectURL(repo, "issues", 42)
	reply := func(subjectType string, number int) *githubReplyTarget {
		return &githubReplyTarget{
			Version: 1, Kind: "discussion_comment", Repository: repo,
			SubjectType: subjectType, Number: number, SubjectID: "1",
		}
	}
	pull := githubObjectID{Kind: githubObjectPullKind, Repository: repo, Number: 30}
	issue := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	for _, tc := range []struct {
		name     string
		threadID string
		meta     map[string]any
		target   *githubReplyTarget
		want     githubObjectID
		ok       bool
	}{
		{
			name: "pull issue comment", threadID: pullThread,
			meta:   map[string]any{"objectType": "issue_comment", "number": 30},
			target: reply("pull_request", 30), want: pull, ok: true,
		},
		{
			name: "pull issue comment without reply target", threadID: pullThread,
			meta: map[string]any{"objectType": "issue_comment", "number": 30},
			want: pull, ok: true,
		},
		{
			name: "issue comment", threadID: issueThread,
			meta:   map[string]any{"objectType": "issue_comment", "number": 42},
			target: reply("issue", 42), want: issue, ok: true,
		},
		{
			name: "issue comment without reply target", threadID: issueThread,
			meta: map[string]any{"objectType": "issue_comment", "number": 42},
			want: issue, ok: true,
		},
		{
			name: "pull review comment", threadID: pullThread,
			meta:   map[string]any{"objectType": "review_comment", "number": 30},
			target: reply("pull_request", 30), want: pull, ok: true,
		},
		{
			name: "legacy parent URL", threadID: pullThread,
			want: pull, ok: true,
		},
		{
			name:   "legacy reply target without parent URL",
			meta:   map[string]any{"objectType": "issue_comment", "number": 30},
			target: reply("pull_request", 30), want: pull, ok: true,
		},
		{
			name: "explicit pull metadata without parent URL",
			meta: map[string]any{"objectType": "pull_request", "number": 30},
			want: pull, ok: true,
		},
		{
			name: "ambiguous issue comment without object evidence",
			meta: map[string]any{"objectType": "issue_comment", "number": 30},
		},
		{
			name: "explicit type conflicts with parent URL", threadID: pullThread,
			meta:   map[string]any{"objectType": "issue", "number": 30},
			target: reply("pull_request", 30),
		},
		{
			name: "comment number conflicts with parent URL", threadID: pullThread,
			meta:   map[string]any{"objectType": "issue_comment", "number": 31},
			target: reply("pull_request", 30),
		},
		{
			name: "reply target conflicts with parent URL", threadID: pullThread,
			meta:   map[string]any{"objectType": "issue_comment", "number": 30},
			target: reply("issue", 30),
		},
		{
			name: "reply target repository conflicts", threadID: pullThread,
			meta: map[string]any{"objectType": "issue_comment", "number": 30},
			target: &githubReplyTarget{
				Version: 1, Kind: "discussion_comment", Repository: "demo/other",
				SubjectType: "pull_request", Number: 30, SubjectID: "1",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := policyQueuedPayload(t, "message", tc.threadID, tc.meta, tc.target)
			object, ok := githubQueuedObject(repo, payload)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, object)
		})
	}
}

func TestGitHubLabelFilterDeliversPullIssueComment(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	server := newPolicyPullServer(t, repo, now.Add(-time.Hour))
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	object := githubObjectID{Kind: githubObjectPullKind, Repository: repo, Number: 42}
	watch := githubStreamState{Active: true}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: object,
		Policy: githubPolicyRecord{
			Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
			Admitted: true, EverFollowed: true,
		},
		Watch: &watch, EnabledAt: now.Add(-time.Hour),
	})
	require.NoError(t, err)
	payload := policyQueuedPayload(t, "pull-comment-42", githubObjectURL(repo, "pull", 42),
		map[string]any{"objectType": "issue_comment", "number": 42},
		&githubReplyTarget{
			Version: 1, Kind: "discussion_comment", Repository: repo,
			SubjectType: "pull_request", Number: 42, SubjectID: "7042",
		})
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_pending (account_id, repository, message_id, payload)
		VALUES ('1', ?, ?, ?)`, repo, "pull-comment-42", payload)
	require.NoError(t, err)
	trigger := githubTrigger{
		config: config, store: store, core: core,
		api: newGitHubAPI(server.URL, "fixture", time.Second), interval: time.Minute,
		log: json.NewEncoder(io.Discard),
	}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.Equal(t, []string{"pull-comment-42"}, recorder.submitted())
	require.Zero(t, policyPendingCount(t, store, repo, ""))
	state, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, "accepted", state.Policy.InFlight)
	require.Empty(t, state.Policy.LastError)
	status, err := store.readStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, "accepted", status.Repositories[repo].Objects[object.key()].InFlight)
}

func TestGitHubLabelFilterRejectsConflictAndClearsPendingInFlight(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	object := githubObjectID{Kind: githubObjectPullKind, Repository: repo, Number: 30}
	watch := githubStreamState{Active: true}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: object,
		Policy: githubPolicyRecord{
			Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
			Admitted: true, EverFollowed: true, InFlight: "pending",
		},
		Watch: &watch, EnabledAt: time.Now().UTC().Add(-time.Hour),
	})
	require.NoError(t, err)
	payload := policyQueuedPayload(t, "conflicting-30", githubObjectURL(repo, "pull", 30),
		map[string]any{"objectType": "issue", "number": 30},
		&githubReplyTarget{
			Version: 1, Kind: "discussion_comment", Repository: repo,
			SubjectType: "pull_request", Number: 30, SubjectID: "7030",
		})
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_pending (account_id, repository, message_id, payload)
		VALUES ('1', ?, ?, ?)`, repo, "conflicting-30", payload)
	require.NoError(t, err)
	core, err := coreclient.New("http://127.0.0.1:1", time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	trigger := githubTrigger{config: config, store: store, core: core, log: json.NewEncoder(io.Discard)}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_object_unverified"))
	require.Zero(t, policyPendingCount(t, store, repo, ""))
	state, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, "rejected", state.Policy.InFlight)
	require.Equal(t, "github_object_unverified", state.Policy.LastError)
	status, err := store.readStatus(ctx)
	require.NoError(t, err)
	identity := status.Repositories[repo].Objects[object.key()]
	require.Equal(t, "rejected", identity.InFlight)
	require.Equal(t, "github_object_unverified", identity.LastError)
}

var _ = githubv4.Int(0)
