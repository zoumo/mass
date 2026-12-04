package exporter

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

type processCLICall struct {
	args  []string
	stdin string
}

type processMultica struct {
	t           *testing.T
	workspaceID string
	projectID   string
	issues      map[string]*MirrorIssue
	manual      map[string]map[string]any
	calls       []processCLICall
	events      []string
	next        int
}

func newProcessMultica(t *testing.T) *processMultica {
	t.Helper()
	return &processMultica{
		t:           t,
		workspaceID: testWorkspaceID,
		projectID:   testProjectID,
		issues:      map[string]*MirrorIssue{},
		manual:      map[string]map[string]any{},
	}
}

func (f *processMultica) Run(_ context.Context, binary string, args []string, stdin string) ([]byte, error) {
	f.t.Helper()
	require.Equal(f.t, "fixture-multica", binary)
	f.calls = append(f.calls, processCLICall{args: append([]string(nil), args...), stdin: stdin})
	service := multicaServiceArgs(args)
	require.NotEmpty(f.t, service)
	switch service[0] {
	case "workspace":
		require.Equal(f.t, []string{"workspace", "get", "zoumo-zj", "--output", "json"}, service)
		return json.Marshal(map[string]string{"id": f.workspaceID})
	case "project":
		require.Equal(f.t, []string{"project", "list", "--output", "json"}, service)
		return json.Marshal([]map[string]string{
			{"id": "4548b0e9-c0b0-4288-b34d-e4e4aefb1189", "title": "unrelated"},
			{"id": f.projectID, "title": "mass"},
		})
	case "issue":
		return f.runIssue(service, stdin)
	default:
		require.FailNow(f.t, "unexpected Multica command", "%v", service)
		return nil, nil
	}
}

func (f *processMultica) runIssue(args []string, stdin string) ([]byte, error) {
	f.t.Helper()
	require.GreaterOrEqual(f.t, len(args), 2)
	switch args[1] {
	case "list":
		key, ok := flagValue(args, "--metadata")
		require.True(f.t, ok)
		key = strings.TrimPrefix(key, sourceKeyMetadata+"=")
		var matches []MirrorIssue
		for _, issue := range f.issues {
			if issue.Metadata[sourceKeyMetadata] == key {
				matches = append(matches, *cloneProcessIssue(issue))
			}
		}
		return json.Marshal(map[string]any{"issues": matches, "has_more": false})
	case "search":
		require.GreaterOrEqual(f.t, len(args), 3)
		key := args[2]
		var matches []MirrorIssue
		for _, issue := range f.issues {
			if hasDescriptionMarker(issue.Description, key) {
				matches = append(matches, *cloneProcessIssue(issue))
			}
		}
		return json.Marshal(map[string]any{"issues": matches})
	case "create":
		return f.createIssue(args, stdin)
	case "get":
		require.GreaterOrEqual(f.t, len(args), 3)
		issue, ok := f.issues[args[2]]
		require.True(f.t, ok, args[2])
		return json.Marshal(cloneProcessIssue(issue))
	case "update":
		return f.updateIssue(args, stdin)
	case "metadata":
		return f.setMetadata(args)
	default:
		require.FailNow(f.t, "unexpected issue command", "%v", args)
		return nil, nil
	}
}

func (f *processMultica) createIssue(args []string, description string) ([]byte, error) {
	f.t.Helper()
	title, ok := flagValue(args, "--title")
	require.True(f.t, ok)
	parent, _ := flagValue(args, "--parent")
	status, _ := flagValue(args, "--status")
	f.next++
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", f.next)
	issue := &MirrorIssue{
		ID: id, WorkspaceID: f.workspaceID, ProjectID: f.projectID,
		Title: title, Description: description, Status: status, ParentID: parent,
		Metadata: map[string]any{},
	}
	kind := "issue"
	if parent == "" {
		kind = "topic"
	}
	f.events = append(f.events, "create "+kind)
	f.issues[id] = issue
	f.manual[id] = map[string]any{
		"comments":    []string{"human comment"},
		"labels":      []string{"human-label"},
		"assignee_id": "human-owner",
	}
	return json.Marshal(cloneProcessIssue(issue))
}

func (f *processMultica) updateIssue(args []string, description string) ([]byte, error) {
	f.t.Helper()
	require.GreaterOrEqual(f.t, len(args), 3)
	issue, ok := f.issues[args[2]]
	require.True(f.t, ok, args[2])
	issue.Title, _ = flagValue(args, "--title")
	issue.Description = description
	issue.ParentID, _ = flagValue(args, "--parent")
	issue.Status, _ = flagValue(args, "--status")
	f.events = append(f.events, "update issue")
	return json.Marshal(cloneProcessIssue(issue))
}

func (f *processMultica) setMetadata(args []string) ([]byte, error) {
	f.t.Helper()
	require.GreaterOrEqual(f.t, len(args), 7)
	require.Equal(f.t, "set", args[2])
	issue, ok := f.issues[args[3]]
	require.True(f.t, ok, args[3])
	key, keyOK := flagValue(args, "--key")
	value, valueOK := flagValue(args, "--value")
	require.True(f.t, keyOK && valueOK)
	issue.Metadata[key] = value
	return json.Marshal(map[string]string{key: value})
}

func multicaServiceArgs(args []string) []string {
	for index := 0; index < len(args); {
		switch args[index] {
		case "--profile", "--server-url", "--workspace-id":
			index += 2
		default:
			return args[index:]
		}
	}
	return nil
}

func flagValue(args []string, name string) (string, bool) {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == name {
			return args[index+1], true
		}
	}
	return "", false
}

func cloneProcessIssue(issue *MirrorIssue) *MirrorIssue {
	result := *issue
	result.Metadata = map[string]any{}
	maps.Copy(result.Metadata, issue.Metadata)
	return &result
}

func (f *processMultica) byKey(t *testing.T, key string) *MirrorIssue {
	t.Helper()
	issue := f.lookupByKey(key)
	if issue == nil {
		require.FailNow(t, "missing Multica issue", key)
	}
	return issue
}

func (f *processMultica) lookupByKey(key string) *MirrorIssue {
	for _, issue := range f.issues {
		if issue.Metadata[sourceKeyMetadata] == key || hasDescriptionMarker(issue.Description, key) {
			return issue
		}
	}
	return nil
}

func (f *processMultica) countKind(t *testing.T, kind string) int {
	t.Helper()
	count := 0
	for _, issue := range f.issues {
		if issue.Metadata[sourceKindMetadata] == kind {
			count++
		}
	}
	return count
}

type recordingTransport struct {
	base    http.RoundTripper
	methods []string
	paths   []string
}

func (r *recordingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	r.methods = append(r.methods, request.Method)
	r.paths = append(r.paths, request.URL.RequestURI())
	return r.base.RoundTrip(request)
}

func TestIssueExporterUsesRealCoreProcessAndCLIFixture(t *testing.T) {
	fixtureCore := corefixture.New(t)
	process := fixtureCore.Start()

	db := openProcessIssueDB(t, filepath.Join(fixtureCore.Data, "core.sqlite"))
	first := processIssueFixture("mass-t1-i1", "mass-t1", "Issue one", "pending", "2026-11-02T00:00:00.000000000Z", "2026-11-02T00:00:00.000000000Z")
	second := processIssueFixture("mass-t1-i2", "mass-t1", "Issue two", "active", "2026-11-03T00:00:00.000000000Z", "2026-11-03T00:00:00.000000000Z")
	outside := processIssueFixture("mass-t2-i1", "mass-t2", "Outside issue", "active", "2025-11-02T00:00:00.000000000Z", "2026-11-04T00:00:00.000000000Z")
	seedProcessIssueRows(t, db, first, second, outside)

	config := DefaultConfig()
	config.CoreEndpoint = process.Endpoint
	config.TopicCreatedAtFrom = "2026-01-01T00:00:00Z"
	config.StateFile = filepath.Join(t.TempDir(), "state.json")
	config.Multica.Binary = "fixture-multica"
	state, err := OpenState(config.StateFile, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, state.Close()) })

	multica := newProcessMultica(t)
	cli := NewMulticaCLI(config.Multica)
	cli.runner = multica
	recorder := &recordingTransport{base: http.DefaultTransport}
	coreClient := NewCoreClient(config.Endpoint())
	coreClient.HTTP = &http.Client{Timeout: 30 * time.Second, Transport: recorder}
	sync := New(config, state, coreClient, cli)

	require.NoError(t, sync.RunOnce(t.Context()))
	require.Equal(t, []string{"create topic", "create issue", "create issue"}, multica.events[:3])
	require.Equal(t, 1, multica.countKind(t, "topic"))
	require.Equal(t, 2, multica.countKind(t, "issue"))
	parent := multica.byKey(t, "mass/topic/mass-t1")
	firstCard := multica.byKey(t, "mass/issue/mass-t1-i1")
	secondCard := multica.byKey(t, "mass/issue/mass-t1-i2")
	require.Equal(t, parent.ID, firstCard.ParentID)
	require.Equal(t, parent.ID, secondCard.ParentID)
	require.Equal(t, "mass", firstCard.Metadata[coreMetadata])
	require.Equal(t, "mass-t1-i1", firstCard.Metadata[sourceIDMetadata])
	require.Equal(t, "issue", firstCard.Metadata[sourceKindMetadata])
	require.Equal(t, "mass/issue/mass-t1-i1", firstCard.Metadata[sourceKeyMetadata])
	require.NotEmpty(t, firstCard.Metadata[sourceTimeMetadata])
	require.Equal(t, "todo", firstCard.Status)
	require.Equal(t, "in_progress", secondCard.Status)
	require.Contains(t, firstCard.Description, "- 源 ID: mass-t1-i1")
	require.Contains(t, firstCard.Description, "- 父 Topic ID: mass-t1")
	require.Contains(t, firstCard.Description, "- Core 状态: pending")
	require.Contains(t, firstCard.Description, "- 阻塞数量: 0")
	require.Contains(t, firstCard.Description, "- 最近 Report: 无")
	require.NotContains(t, firstCard.Description, "Private goal")
	require.NotContains(t, firstCard.Description, "Private report")
	require.NotContains(t, firstCard.Description, "Private blocker")
	require.Nil(t, multica.lookupByKey("mass/topic/mass-t2"))

	first["title"] = "Issue one updated"
	first["status"] = "active"
	first["currentSessionBindingId"] = "binding-progress"
	first["goalRevision"] = 1
	first["reports"] = []any{map[string]any{
		"id": "mass-t1-i1-r1", "kind": "progress", "summary": "Private report",
		"createdAt": "2026-11-05T01:00:00.000000000Z", "sessionBindingId": "binding-progress",
		"goalRevision": 1, "historical": false,
	}}
	updateProcessIssue(t, db, first, "2026-11-05T01:00:00.000000000Z")
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/mass-t1-i1")
	require.Equal(t, "Issue one updated", firstCard.Title)
	require.Equal(t, "in_progress", firstCard.Status)
	require.Contains(t, firstCard.Description, "- 最近 Report 类型: progress")
	require.Contains(t, firstCard.Description, "- 最近 Report 提交时间: 2026-11-05T01:00:00.000000000Z")
	require.NotContains(t, firstCard.Description, "Private report")
	require.Equal(t, 1, multica.countKind(t, "topic"))

	second["status"] = "blocked"
	second["blockers"] = []any{map[string]any{
		"id": "mass-t1-i2-b1", "kind": "human", "reason": "Private blocker",
	}}
	second["updatedAt"] = "2026-11-06T00:00:00.000000000Z"
	updateProcessIssue(t, db, second, "2026-11-06T00:00:00.000000000Z")
	require.NoError(t, sync.RunOnce(t.Context()))
	secondCard = multica.byKey(t, "mass/issue/mass-t1-i2")
	require.Equal(t, "blocked", secondCard.Status)
	require.Contains(t, secondCard.Description, "- 阻塞数量: 1")
	require.NotContains(t, secondCard.Description, "Private blocker")

	first["status"] = "completed"
	first["currentSessionBindingId"] = ""
	first["completion"] = map[string]any{
		"reason": "Verified", "evidence": []string{"check"}, "completedAt": "2026-11-07T00:00:00.000000000Z",
		"sessionBindingId": "binding-progress",
	}
	updateProcessIssue(t, db, first, "2026-11-07T00:00:00.000000000Z")
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/mass-t1-i1")
	require.Equal(t, "done", firstCard.Status)
	require.Contains(t, firstCard.Description, "- 最近 Report: 无")
	require.NotContains(t, firstCard.Description, "progress")

	first["status"] = "pending"
	first["reopening"] = map[string]any{
		"reason": "Reopened", "at": "2026-11-08T00:00:00.000000000Z", "sessionBindingId": "topic-binding",
	}
	updateProcessIssue(t, db, first, "2026-11-08T00:00:00.000000000Z")
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/mass-t1-i1")
	require.Equal(t, "todo", firstCard.Status)
	require.Contains(t, firstCard.Description, "- 最近 Report: 无")

	first["status"] = "active"
	first["currentSessionBindingId"] = "binding-new"
	first["goalRevision"] = 2
	updateProcessIssue(t, db, first, "2026-11-09T00:00:00.000000000Z")
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/mass-t1-i1")
	require.Equal(t, "in_progress", firstCard.Status)
	require.Contains(t, firstCard.Description, "- 最近 Report: 无")

	first["reports"] = []any{map[string]any{
		"id": "mass-t1-i1-r2", "kind": "ready", "summary": "Private report",
		"createdAt": "2026-11-10T01:00:00.000000000Z", "sessionBindingId": "binding-new",
		"goalRevision": 1, "historical": false,
	}}
	updateProcessIssue(t, db, first, "2026-11-10T01:00:00.000000000Z")
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/mass-t1-i1")
	require.Contains(t, firstCard.Description, "- 最近 Report: 无")
	require.NotContains(t, firstCard.Description, "ready")

	first["reports"] = []any{map[string]any{
		"id": "mass-t1-i1-r3", "kind": "ready", "summary": "Private report",
		"createdAt": "2026-11-11T01:00:00.000000000Z", "sessionBindingId": "binding-new",
		"goalRevision": 2, "historical": false,
	}}
	updateProcessIssue(t, db, first, "2026-11-11T01:00:00.000000000Z")
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/mass-t1-i1")
	require.Contains(t, firstCard.Description, "- 最近 Report 类型: ready")

	summaryConfig := config
	summaryConfig.StateFile = filepath.Join(t.TempDir(), "summary-state.json")
	summaryConfig.IncludeSummaries = true
	summaryState, err := OpenState(summaryConfig.StateFile, summaryConfig)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, summaryState.Close()) })
	require.NoError(t, New(summaryConfig, summaryState, coreClient, cli).RunOnce(t.Context()))
	require.Contains(t, multica.byKey(t, "mass/issue/mass-t1-i1").Description, "- 目标摘要: Private goal")
	require.Contains(t, multica.byKey(t, "mass/issue/mass-t1-i1").Description, "- Report 摘要: Private report")
	require.Contains(t, multica.byKey(t, "mass/issue/mass-t1-i2").Description, "**阻塞摘要**")
	require.Contains(t, multica.byKey(t, "mass/issue/mass-t1-i2").Description, "human: Private blocker")

	for id, values := range multica.manual {
		require.Equal(t, []string{"human comment"}, values["comments"], id)
		require.Equal(t, []string{"human-label"}, values["labels"], id)
		require.Equal(t, "human-owner", values["assignee_id"], id)
	}
	for _, call := range multica.calls {
		service := multicaServiceArgs(call.args)
		if len(service) >= 2 && service[0] == "issue" && service[1] == "create" {
			require.False(t, hasFlag(call.args, "--assignee"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--agent"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--labels"), "%v", call.args)
		}
		if len(service) >= 2 && service[0] == "issue" && service[1] == "update" {
			require.True(t, hasFlag(call.args, "--no-start"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--assignee"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--agent"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--labels"), "%v", call.args)
		}
	}
	require.NotEmpty(t, recorder.methods)
	for _, method := range recorder.methods {
		require.Equal(t, http.MethodGet, method)
	}
	require.Contains(t, strings.Join(recorder.paths, "\n"), "/apis/core/v1/issues?")
	require.Contains(t, strings.Join(recorder.paths, "\n"), "view=sync")
	require.Contains(t, strings.Join(recorder.paths, "\n"), "includeSummaries=true")
	require.Nil(t, multica.lookupByKey("mass/topic/mass-t2"))
	for _, issue := range multica.issues {
		require.NotEqual(t, "mass/issue/mass-t2-i1", issue.Metadata[sourceKeyMetadata])
	}
}

func TestIssueExporterReadsRoleReportsAndLifecycle(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	fixtureCore := corefixture.New(t)
	fixtureCore.ConfigureExecution(boundary.URL)
	process := fixtureCore.Start()

	router := corefixture.WaitBinding(t, process, "router", "", "ready")
	input := corefixture.SubmitTriggerInput(t, process, fixtureCore, corefixture.TriggerInput("exporter-role-lifecycle"))
	decision := corefixture.Decide(t, process, corefixture.RoleToken(t, fixtureCore, router),
		corefixture.NewRoute("exporter-role-lifecycle", []string{input.MessageID}, fixtureCore.Dir))
	topicBinding := corefixture.WaitBinding(t, process, "topic", decision.Targets[0].TopicID, "ready")
	topicToken := corefixture.RoleToken(t, fixtureCore, topicBinding)

	firstInput := corefixture.IssueInput(fixtureCore.Dir, "role-issue-one")
	firstInput.Title = "Role Issue one"
	firstInput.Goal = "Private Role goal"
	first := corefixture.RoleWork[core.WorkReceipt](t, process, topicToken, "create_issue", firstInput)
	secondInput := corefixture.IssueInput(fixtureCore.Dir, "role-issue-two")
	secondInput.Title = "Role Issue two"
	secondInput.Goal = "Private second goal"
	second := corefixture.RoleWork[core.WorkReceipt](t, process, topicToken, "create_issue", secondInput)
	require.Equal(t, "pending", first.Issue.Status)
	require.Equal(t, "pending", second.Issue.Status)

	config := DefaultConfig()
	config.CoreEndpoint = process.Endpoint
	config.TopicCreatedAtFrom = "2020-01-01T00:00:00Z"
	config.StateFile = filepath.Join(t.TempDir(), "role-state.json")
	config.Multica.Binary = "fixture-multica"
	state, err := OpenState(config.StateFile, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, state.Close()) })
	multica := newProcessMultica(t)
	cli := NewMulticaCLI(config.Multica)
	cli.runner = multica
	recorder := &recordingTransport{base: http.DefaultTransport}
	coreClient := NewCoreClient(config.Endpoint())
	coreClient.HTTP = &http.Client{Timeout: 30 * time.Second, Transport: recorder}
	sync := New(config, state, coreClient, cli)

	require.NoError(t, sync.RunOnce(t.Context()))
	require.Equal(t, 1, multica.countKind(t, "topic"))
	require.Equal(t, 2, multica.countKind(t, "issue"))
	firstCard := multica.byKey(t, "mass/issue/"+first.Issue.ID)
	secondCard := multica.byKey(t, "mass/issue/"+second.Issue.ID)
	parent := multica.byKey(t, "mass/topic/"+topicBinding.OwnerID)
	require.Equal(t, parent.ID, firstCard.ParentID)
	require.Equal(t, parent.ID, secondCard.ParentID)
	require.Equal(t, "todo", firstCard.Status)
	require.Equal(t, "todo", secondCard.Status)

	edited := corefixture.RoleWork[core.WorkReceipt](t, process, topicToken, "update_issue", map[string]any{
		"operationId": "role-edit-one", "issueId": first.Issue.ID, "expectedRevision": first.Issue.Revision,
		"title": "Role Issue one updated",
	})
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/"+first.Issue.ID)
	require.Equal(t, "Role Issue one updated", firstCard.Title)

	started := corefixture.RoleWork[core.WorkReceipt](t, process, topicToken, "start_issue",
		corefixture.StartRequest("role-start-one", edited.Issue))
	require.NotNil(t, started.SessionBinding)
	issueBinding := corefixture.WaitBinding(t, process, "issue", started.SessionBinding.ID, "ready")
	issueToken := corefixture.RoleToken(t, fixtureCore, issueBinding)
	corefixture.WaitWorkEvent(t, process, started.SessionBinding.StartEventID, "sent")
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/"+first.Issue.ID)
	require.Equal(t, "in_progress", firstCard.Status)

	firstReport := corefixture.RoleWork[core.Report](t, process, issueToken, "submit_report", core.ReportRequest{
		OperationID: "role-progress", Kind: "progress", Summary: "Private Role report",
		GoalRevision: issueBinding.StartGoalRevision,
	})
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/"+first.Issue.ID)
	require.Contains(t, firstCard.Description, "- 最近 Report 类型: progress")
	require.Contains(t, firstCard.Description, "- 最近 Report 提交时间: "+firstReport.CreatedAt)
	require.NotContains(t, firstCard.Description, "Private Role report")

	goalChanged := corefixture.RoleWork[core.WorkReceipt](t, process, topicToken, "issue_update_requirements",
		core.UpdateRequirementsRequest{
			OperationID: "role-goal-change", IssueID: first.Issue.ID, ExpectedRevision: started.Issue.Revision,
			Goal: "Updated private Role goal",
		})
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/"+first.Issue.ID)
	require.Contains(t, firstCard.Description, "- 最近 Report: 无")
	require.NotContains(t, firstCard.Description, "progress")

	ready := corefixture.RoleWork[core.Report](t, process, issueToken, "submit_report", core.ReportRequest{
		OperationID: "role-ready", Kind: "ready", Summary: "Private Role ready report",
		GoalRevision: goalChanged.Issue.RequirementsRevision,
	})
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/"+first.Issue.ID)
	require.Contains(t, firstCard.Description, "- 最近 Report 类型: ready")
	require.Contains(t, firstCard.Description, "- 最近 Report 提交时间: "+ready.CreatedAt)

	blocked := corefixture.RoleWork[core.WorkReceipt](t, process, topicToken, "issue_update_blockers",
		core.UpdateBlockersRequest{
			OperationID: "role-block", IssueID: first.Issue.ID, ExpectedRevision: goalChanged.Issue.Revision,
			Add: []core.BlockerInput{corefixture.Human("Private Role blocker")},
		})
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/"+first.Issue.ID)
	require.Equal(t, "blocked", firstCard.Status)
	require.Contains(t, firstCard.Description, "- Core 状态: blocked")
	require.Contains(t, firstCard.Description, "- 阻塞数量: 1")
	require.NotContains(t, firstCard.Description, "Private Role blocker")
	require.Contains(t, firstCard.Description, "- 最近 Report 类型: ready")

	resolved := corefixture.RoleWork[core.WorkReceipt](t, process, topicToken, "issue_update_blockers",
		core.UpdateBlockersRequest{
			OperationID: "role-resolve", IssueID: first.Issue.ID, ExpectedRevision: blocked.Issue.Revision,
			Resolve:         []core.BlockerResolution{{BlockerID: blocked.Issue.Blockers[0].ID, Reason: "Role check passed"}},
			UnblockedStatus: "pending",
		})
	completion := core.CompleteRequest{
		OperationID: "role-complete", ExpectedRevision: resolved.Issue.Revision,
		Reason: "Verified Role lifecycle", Evidence: []string{"tests/export"},
	}
	completed := corefixture.RoleWork[core.WorkReceipt](t, process, topicToken, "issue_complete",
		core.CompleteIssueRequest{CompleteRequest: completion, IssueID: first.Issue.ID})
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/"+first.Issue.ID)
	require.Equal(t, "done", firstCard.Status)
	require.Contains(t, firstCard.Description, "- Core 状态: completed")
	require.Contains(t, firstCard.Description, "- 最近 Report: 无")
	require.NotContains(t, firstCard.Description, "ready")

	corefixture.RoleWork[core.WorkReceipt](t, process, topicToken, "issue_reopen",
		corefixture.IssueLifecycle("role-reopen", completed.Issue))
	require.NoError(t, sync.RunOnce(t.Context()))
	firstCard = multica.byKey(t, "mass/issue/"+first.Issue.ID)
	require.Equal(t, "todo", firstCard.Status)
	require.Contains(t, firstCard.Description, "- Core 状态: pending")
	require.Contains(t, firstCard.Description, "- 最近 Report: 无")
	require.NotContains(t, firstCard.Description, "ready")
	require.Equal(t, 1, multica.countKind(t, "topic"))
	require.Equal(t, 2, multica.countKind(t, "issue"))

	for id, values := range multica.manual {
		require.Equal(t, []string{"human comment"}, values["comments"], id)
		require.Equal(t, []string{"human-label"}, values["labels"], id)
		require.Equal(t, "human-owner", values["assignee_id"], id)
	}
	for _, call := range multica.calls {
		service := multicaServiceArgs(call.args)
		if len(service) >= 2 && service[0] == "issue" && service[1] == "create" {
			require.False(t, hasFlag(call.args, "--assignee"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--agent"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--labels"), "%v", call.args)
		}
		if len(service) >= 2 && service[0] == "issue" && service[1] == "update" {
			require.True(t, hasFlag(call.args, "--no-start"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--assignee"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--agent"), "%v", call.args)
			require.False(t, hasFlag(call.args, "--labels"), "%v", call.args)
		}
	}
	require.NotEmpty(t, recorder.methods)
	for _, method := range recorder.methods {
		require.Equal(t, http.MethodGet, method)
	}
}

func hasFlag(args []string, name string) bool {
	return slices.Contains(args, name)
}

func openProcessIssueDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func processIssueFixture(id, topicID, title, status, createdAt, updatedAt string) map[string]any {
	return map[string]any{
		"id": id, "topicId": topicID, "title": title, "goal": "Private goal",
		"status": status, "revision": 1, "createdAt": createdAt, "updatedAt": updatedAt,
		"goalRevision": 0, "blockers": []any{}, "resolvedBlockers": []any{}, "reports": []any{},
	}
}

func seedProcessIssueRows(t *testing.T, db *sql.DB, first, second, outside map[string]any) {
	t.Helper()
	topics := []map[string]any{
		{
			"id": "mass-t1", "title": "Parent", "status": "active", "revision": 1,
			"createdAt": "2026-02-01T00:00:00.000000000Z", "updatedAt": "2026-11-05T00:00:00.000000000Z",
		},
		{
			"id": "mass-t2", "title": "Outside", "status": "active", "revision": 1,
			"createdAt": "2025-02-01T00:00:00.000000000Z", "updatedAt": "2026-11-06T00:00:00.000000000Z",
		},
	}
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	for index, topic := range topics {
		raw, err := json.Marshal(topic)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `INSERT INTO topics(seq,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(?,?,?,?,?,?)`, index+1, topic["createdAt"], topic["updatedAt"], raw, fmt.Sprintf("topic-%d", index+1), "")
		require.NoError(t, err)
	}
	for _, issue := range []struct {
		number int
		body   map[string]any
	}{
		{1, first}, {2, second}, {1, outside},
	} {
		raw, err := json.Marshal(issue.body)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `INSERT INTO issues(topic_id,number,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(?,?,?,?,?,?,?)`, issue.body["topicId"], issue.number, issue.body["createdAt"], issue.body["updatedAt"],
			raw, fmt.Sprintf("issue-%s-%d", issue.body["topicId"], issue.number), "")
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
}

func updateProcessIssue(t *testing.T, db *sql.DB, issue map[string]any, updatedAt string) {
	t.Helper()
	issue["updatedAt"] = updatedAt
	raw, err := json.Marshal(issue)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE issues SET body=?,updated_at=? WHERE id=?`, raw, updatedAt, issue["id"])
	require.NoError(t, err)
}
