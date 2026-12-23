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

	var polls, reads, scans, unexpected atomic.Int32
	var deliverNotices, labelChanged atomic.Bool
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
			polls.Add(1)
			items := []githubNotification{}
			if deliverNotices.Load() {
				for number := 1; number <= 5; number++ {
					items = append(items, githubFixtureNotice(2000+number, number, repo, "Issue", "mention", now.Add(5*time.Second)))
				}
			}
			githubFixtureJSON(w, items)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			unexpected.Add(1)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reads.Add(1)
		var q githubFixtureQuery
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			unexpected.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.Contains(q.Query, "issues(") {
			scans.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.Contains(q.Query, "comments(") {
			if q.Variables.Number != 2 && q.Variables.Number != 4 {
				t.Errorf("read comments for rejected Issue %d", q.Variables.Number)
			}
			githubFixtureObject(w, q, map[string]any{"comments": githubFixturePage([]any{}, "")})
			return
		}
		if strings.Contains(q.Query, "issue(number:") {
			labels, ok := issues[q.Variables.Number]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if q.Variables.Number == 6 && labelChanged.Load() {
				labels = []string{"mass-agent/follow-up"}
			}
			state := "OPEN"
			if q.Variables.Number == 5 {
				state = "CLOSED"
				labels = []string{"mass-agent/follow-up"}
			}
			if !strings.Contains(q.Query, "updatedAt") {
				githubFixtureObject(w, q, map[string]any{
					"state":  state,
					"labels": githubFixturePage(fixtureLabelNodes(labels), ""),
				})
				return
			}
			githubFixtureObject(w, q, map[string]any{
				"fullDatabaseId": strconv.Itoa(2000 + q.Variables.Number), "number": q.Variables.Number,
				"title": fmt.Sprintf("Label filter issue %d", q.Variables.Number), "body": "Current body",
				"state": state, "createdAt": now.Add(-time.Hour), "updatedAt": now,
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
	triggertest.Wait(t, "first Notifications poll", func() bool { return polls.Load() >= 1 })
	labelChanged.Store(true)
	triggertest.Wait(t, "label-only change does not discover an Issue", func() bool { return polls.Load() >= 2 })
	require.Zero(t, reads.Load())
	require.Empty(t, triggertest.ReadMessages(t, f.Endpoint))
	deliverNotices.Store(true)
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
	require.Equal(t, "issue_closed", status.Repositories[repo].Objects["issue/5"].Reason)

	pollsBefore := polls.Load()
	triggertest.Wait(t, "repeated notifications do not replay admissions", func() bool {
		return polls.Load() > pollsBefore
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
	require.Zero(t, scans.Load())
	require.Zero(t, unexpected.Load())
}

func fixtureLabelNodes(labels []string) []any {
	nodes := make([]any, 0, len(labels))
	for _, label := range labels {
		nodes = append(nodes, map[string]any{"name": label})
	}
	return nodes
}
