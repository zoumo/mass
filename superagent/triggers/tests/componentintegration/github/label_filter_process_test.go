package github_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

func TestGitHubLabelFilterProcessAdmitsOnlyFollowUpIssues(t *testing.T) {
	t.Parallel()
	f := newGitHubCoreFixture(t)
	const repo = "demo/filtered"
	now := time.Now().UTC().Truncate(time.Second)
	issues := make(map[int][]string, 10)
	for number := 1; number <= 10; number++ {
		issues[number] = []string{"mass-agent/needs-triage"}
	}
	issues[2] = []string{"mass-agent/follow-up", "mass-agent/needs-info"}
	issues[3] = []string{"mass-agent/follow-up", "mass-agent/ignore"}
	issues[4] = []string{"mass-agent/follow-up", "mass-agent/needs-triage"}

	var scans, unexpected atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+githubFixtureToken {
			t.Error("GitHub fixture received an unexpected token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/user" {
			githubFixtureJSON(w, map[string]any{"id": json.Number(githubFixtureAccount)})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/notifications" {
			githubFixtureJSON(w, []githubNotification{})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			unexpected.Add(1)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var q githubFixtureQuery
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			unexpected.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.Contains(q.Query, "issues(") {
			scans.Add(1)
			nodes := make([]any, 0, len(issues))
			for number, labels := range issues {
				nodes = append(nodes, map[string]any{
					"fullDatabaseId": strconv.Itoa(2000 + number), "number": number, "state": "OPEN",
					"createdAt": now.Add(-time.Hour), "updatedAt": now, "__typename": "Issue",
					"labels": githubFixturePage(fixtureLabelNodes(labels), ""),
				})
			}
			githubFixtureRepo(w, map[string]any{"issues": githubFixturePage(nodes, "")})
			return
		}
		if strings.Contains(q.Query, "comments(") {
			githubFixtureObject(w, q, map[string]any{"comments": githubFixturePage([]any{}, "")})
			return
		}
		if strings.Contains(q.Query, "issue(number:") {
			labels, ok := issues[q.Variables.Number]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if !strings.Contains(q.Query, "updatedAt") {
				githubFixtureObject(w, q, map[string]any{
					"state":  "OPEN",
					"labels": githubFixturePage(fixtureLabelNodes(labels), ""),
				})
				return
			}
			githubFixtureObject(w, q, map[string]any{
				"fullDatabaseId": strconv.Itoa(2000 + q.Variables.Number), "number": q.Variables.Number,
				"title": fmt.Sprintf("Label filter issue %d", q.Variables.Number), "body": "Current body",
				"state": "OPEN", "createdAt": now.Add(-time.Hour), "updatedAt": now,
				"labels": githubFixturePage(fixtureLabelNodes(labels), ""),
			})
			return
		}
		unexpected.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(fixture.Close)

	config := githubTestConfig(f)
	config.LabelFilterEnabled = true
	config.Repositories = []githubRepository{{Repository: repo}}
	p, statusURL := startGitHubFixture(t, fixture.URL, config)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && len(triggertest.ReadMessages(t, f.Endpoint)) != 2 {
		time.Sleep(20 * time.Millisecond)
	}
	if len(triggertest.ReadMessages(t, f.Endpoint)) != 2 {
		t.Fatalf("two follow-up Issues admitted once: status=%+v\n%s",
			readGitHubStatus(t, statusURL), p.Text())
	}
	status := readGitHubStatus(t, statusURL)
	require.Equal(t, "follow", status.Repositories[repo].Objects["issue/2"].State)
	require.Equal(t, "follow", status.Repositories[repo].Objects["issue/4"].State)
	require.Equal(t, "blocked", status.Repositories[repo].Objects["issue/3"].State)
	require.Equal(t, "ignore", status.Repositories[repo].Objects["issue/3"].Reason)
	require.Equal(t, "blocked", status.Repositories[repo].Objects["issue/1"].State)
	require.Equal(t, "missing_follow_up", status.Repositories[repo].Objects["issue/1"].Reason)

	triggertest.Wait(t, "repeated scans do not replay admissions", func() bool {
		return scans.Load() >= 3
	})
	require.Eventually(t, func() bool {
		return readGitHubStatus(t, statusURL).Repositories[repo].Backlog == 0
	}, 5*time.Second, 50*time.Millisecond)
	messages := triggertest.ReadMessages(t, f.Endpoint)
	require.Len(t, messages, 2)
	numbers := make([]int, 0, len(messages))
	for _, message := range messages {
		meta := githubMessageMeta(message)
		require.Equal(t, "opened", meta["observation"])
		numbers = append(numbers, int(meta["number"].(float64)))
	}
	require.ElementsMatch(t, []int{2, 4}, numbers)
	require.Zero(t, unexpected.Load())
}

func fixtureLabelNodes(labels []string) []any {
	nodes := make([]any, 0, len(labels))
	for _, label := range labels {
		nodes = append(nodes, map[string]any{"name": label})
	}
	return nodes
}
