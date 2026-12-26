package core_test

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestRouterIssueListPaginationAcrossIndexInstall(t *testing.T) {
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	r := startRoleMCP(t, f, router)
	sources := map[string]string{}
	createIssue := func(op, title string) string {
		t.Helper()
		in := corefixture.TriggerInput(op)
		in.Message.ThreadID = corefixture.FixtureThreadID(op)
		in.ReplyTarget = nil
		message := corefixture.SubmitTriggerInput(t, p, f, in)
		sources[op] = message.MessageID
		request := corefixture.NewRoute(op, f.Dir, message)
		request.Targets[0].Create.Title = title
		return corefixture.Decide(t, p, r.token, request).Targets[0].IssueID
	}
	first := createIssue("issue-list-first", "Project Deployment")
	second := createIssue("issue-list-second", "Deployment Checklist")
	third := createIssue("issue-list-third", "Separate work")
	secondBinding := corefixture.WaitBinding(t, p, "issue", second, "ready")
	issue := startRoleMCP(t, f, secondBinding)
	completed := mcpWork[issuepkg.Issue](t, issue, "complete_issue", corefixture.CompleteIssue("issue-list-complete", 1, sources["issue-list-second"]))
	require.Equal(t, "completed", completed.Status)
	mcpWorkError(t, issue, "list_issues", "forbidden", struct{}{})

	var listed struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(r.call("tools/list", struct{}{})["result"], &listed))
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
		if tool.Name == "list_issues" {
			require.JSONEq(t, `{"type":"object","required":[],"additionalProperties":false,"properties":{
 "query":{"type":"string","minLength":1},"cursor":{"type":"string","minLength":1},
 "limit":{"type":"integer","minimum":1,"maximum":200}}}`, string(tool.InputSchema))
		}
	}
	require.ElementsMatch(t, []string{"get_internal_event", "list_internal_events", "get_trigger_message", "list_trigger_messages", "reply_trigger_message", "get_issue", "list_issues", "route_trigger_messages", "ignore_trigger_messages"}, names)

	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	setCreatedAt := func(id, at string) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), `UPDATE work_items SET created_at=? WHERE type='issue' AND id=?`, at, id)
		require.NoError(t, err)
	}
	const tied = "2026-01-01T00:00:00.000000000Z"
	const later = "2026-01-02T00:00:00.000000000Z"
	setCreatedAt(first, tied)
	setCreatedAt(second, tied)
	setCreatedAt(third, later)
	_, err = db.ExecContext(t.Context(), "DROP INDEX work_items_type_created")
	require.NoError(t, err)

	checkPage := func(result model.Page, ids ...string) []issuepkg.Issue {
		t.Helper()
		require.Len(t, result.Items, len(ids))
		issues := make([]issuepkg.Issue, len(ids))
		for i, id := range ids {
			require.NoError(t, json.Unmarshal(result.Items[i], &issues[i]))
			require.Equal(t, id, issues[i].ID)
		}
		return issues
	}
	// Match the cursor bytes before startup installs the index.
	cursor := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"s":%q,"k":"issues","u":3,"a":%q,"i":%q}`, router.ID, tied, first))
	oldest := mcpWork[model.Page](t, r, "list_issues", map[string]any{"limit": 1})
	checkPage(oldest, first)
	require.Equal(t, cursor, oldest.NextCursor)
	newest := corefixture.Page(t, p, "issues?order=newest&limit=1")
	checkPage(newest, third)
	require.NotEmpty(t, newest.NextCursor)

	fourth := createIssue("issue-list-fourth", "New Deployment")
	setCreatedAt(fourth, tied) // The new row sorts within both cursor ranges.
	p.Stop(t, false)
	var version int
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	require.Equal(t, currentCoreSchemaVersion, version)

	p = f.Start()
	var indexSQL string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT sql FROM sqlite_schema WHERE name='work_items_type_created'").Scan(&indexSQL))
	require.Contains(t, indexSQL, "ON work_items(type,created_at,id)")
	r = startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	continued := mcpWork[model.Page](t, r, "list_issues", map[string]string{"cursor": cursor})
	checkPage(continued, second, third)
	require.Empty(t, continued.NextCursor)
	mcpWorkError(t, r, "list_issues", "invalid_argument", map[string]string{"cursor": cursor, "query": "deploy"})

	continued = corefixture.Page(t, p, "issues?order=newest&limit=1&cursor="+url.QueryEscape(newest.NextCursor))
	checkPage(continued, second)
	require.NotEmpty(t, continued.NextCursor)
	end := corefixture.Page(t, p, "issues?order=newest&cursor="+url.QueryEscape(continued.NextCursor))
	checkPage(end, first)
	require.Empty(t, end.NextCursor)

	matches := mcpWork[model.Page](t, r, "list_issues", map[string]string{"query": "pLoYmEnT"})
	summaries := checkPage(matches, first, second, fourth)
	require.Equal(t, "completed", summaries[1].Status)
	idMatch := mcpWork[model.Page](t, r, "list_issues", map[string]string{"query": "SS-I2"})
	checkPage(idMatch, second)
}
