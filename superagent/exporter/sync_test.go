package exporter

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeCore struct {
	topics          []Topic
	topic           map[string]Topic
	pages           map[string]changePage[Topic]
	requested       []string
	issues          []Issue
	issue           map[string]Issue
	issuePages      map[string]changePage[Issue]
	requestedIssues []string
}

func (f *fakeCore) ListTopics(_ context.Context, _, cursor string, _ int) (changePage[Topic], error) {
	f.requested = append(f.requested, cursor)
	if f.pages != nil {
		return f.pages[cursor], nil
	}
	items := make([]Topic, 0, len(f.topics))
	for _, topic := range f.topics {
		items = append(items, Topic{ID: topic.ID, UpdatedAt: topic.UpdatedAt})
	}
	return changePage[Topic]{Items: items, UpdatedThrough: f.through()}, nil
}

func (f *fakeCore) Topic(_ context.Context, id string) (Topic, error) {
	topic, ok := f.topic[id]
	if !ok {
		return Topic{}, errors.New("topic not found")
	}
	return topic, nil
}

func (f *fakeCore) ListIssues(_ context.Context, _, _, cursor string, _ int) (changePage[Issue], error) {
	f.requestedIssues = append(f.requestedIssues, cursor)
	if f.issuePages != nil {
		return f.issuePages[cursor], nil
	}
	items := make([]Issue, 0, len(f.issues))
	for _, issue := range f.issues {
		items = append(items, Issue{ID: issue.ID, UpdatedAt: issue.UpdatedAt})
	}
	page := changePage[Issue]{Items: items}
	if len(items) != 0 {
		page.UpdatedThrough = f.issueThrough()
	}
	return page, nil
}

func (f *fakeCore) IssueSync(_ context.Context, id string, _ bool) (Issue, error) {
	issue, ok := f.issue[id]
	if !ok {
		return Issue{}, errors.New("issue not found")
	}
	return issue, nil
}

func (f *fakeCore) through() string {
	if len(f.topics) != 0 {
		return f.topics[len(f.topics)-1].UpdatedAt
	}
	return "2026-12-01T00:00:00.000000000Z"
}

func (f *fakeCore) issueThrough() string {
	if len(f.issues) != 0 {
		return f.issues[len(f.issues)-1].UpdatedAt
	}
	return ""
}

type fakeMirror struct {
	issues              map[string]*MirrorIssue
	manual              map[string]map[string]string
	target              MirrorTarget
	nextID              int
	createErr           error
	createErrKeys       map[string]error
	updateErr           error
	metadataErr         error
	hideCreated         bool
	updateWithoutEffect bool
	updates             []UpdateIssue
	metadata            []string
}

func newFakeMirror() *fakeMirror {
	return &fakeMirror{
		issues: map[string]*MirrorIssue{},
		manual: map[string]map[string]string{},
		target: MirrorTarget{WorkspaceID: testWorkspaceID, ProjectID: testProjectID},
	}
}

func (f *fakeMirror) Prepare(context.Context) (MirrorTarget, error) {
	return f.target, nil
}

func (f *fakeMirror) Find(_ context.Context, key string, _ bool) (*MirrorIssue, error) {
	if f.hideCreated {
		return nil, nil
	}
	for _, issue := range f.issues {
		if issue.Metadata[sourceKeyMetadata] == key || hasDescriptionMarker(issue.Description, key) {
			return cloneIssue(issue), nil
		}
	}
	return nil, nil
}

func (f *fakeMirror) Get(_ context.Context, id string) (*MirrorIssue, error) {
	issue, exists := f.issues[id]
	if !exists {
		return nil, errors.New("issue not found")
	}
	return cloneIssue(issue), nil
}

func (f *fakeMirror) Create(_ context.Context, request CreateIssue) (*MirrorIssue, error) {
	f.nextID++
	issue := &MirrorIssue{
		ID:          fmt.Sprintf("m-%d", f.nextID),
		WorkspaceID: f.target.WorkspaceID, ProjectID: f.target.ProjectID,
		Title: request.Title, Description: request.Description, Status: request.Status,
		ParentID: request.ParentID, Metadata: map[string]any{},
	}
	f.issues[issue.ID] = issue
	f.manual[issue.ID] = map[string]string{
		"comments": "human comment", "labels": "human label", "assignee": "human owner",
	}
	if err := f.createErrKeys[request.Key]; err != nil {
		return nil, err
	}
	if f.createErr != nil {
		return nil, f.createErr
	}
	return cloneIssue(issue), nil
}

func (f *fakeMirror) Update(_ context.Context, id string, update UpdateIssue) (*MirrorIssue, error) {
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	issue := f.issues[id]
	if !f.updateWithoutEffect {
		issue.Title, issue.Description, issue.Status, issue.ParentID = update.Title, update.Description, update.Status, update.ParentID
	}
	f.updates = append(f.updates, update)
	return cloneIssue(issue), nil
}

func (f *fakeMirror) SetMetadata(_ context.Context, id, key, value string) error {
	if f.metadataErr != nil {
		return f.metadataErr
	}
	issue := f.issues[id]
	issue.Metadata[key] = value
	f.metadata = append(f.metadata, key)
	return nil
}

func cloneIssue(issue *MirrorIssue) *MirrorIssue {
	result := *issue
	result.Metadata = maps.Clone(issue.Metadata)
	return &result
}

func testExporter(t *testing.T, core CoreReader, mirror Mirror) (*Exporter, *StateStore, Config) {
	t.Helper()
	config := DefaultConfig()
	config.StateFile = filepath.Join(t.TempDir(), "state.json")
	state, err := OpenState(config.StateFile, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, state.Close()) })
	return New(config, state, core, mirror), state, config
}

func TestIssueBeforeParentCreatesOneParentWithoutOrphans(t *testing.T) {
	topic := Topic{
		ID: "mass-t1", Title: "Parent", Status: "active",
		CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000000Z",
	}
	first := Issue{
		ID: "mass-t1-i1", TopicID: topic.ID, Title: "First", Status: "pending",
		CreatedAt: "2026-11-02T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000001Z",
	}
	second := Issue{
		ID: "mass-t1-i2", TopicID: topic.ID, Title: "Second", Status: "active",
		CreatedAt: "2026-11-03T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000002Z",
	}
	core := &fakeCore{
		issues: []Issue{first, second},
		issue:  map[string]Issue{first.ID: first, second.ID: second},
		topic:  map[string]Topic{topic.ID: topic},
	}
	mirror := newFakeMirror()
	sync, _, _ := testExporter(t, core, mirror)

	require.NoError(t, sync.RunOnce(t.Context()))
	require.Len(t, mirror.issues, 3)
	parent := issueByKey(t, mirror, "mass/topic/mass-t1")
	require.NotNil(t, parent)
	firstCard := issueByKey(t, mirror, "mass/issue/mass-t1-i1")
	secondCard := issueByKey(t, mirror, "mass/issue/mass-t1-i2")
	require.Equal(t, parent.ID, firstCard.ParentID)
	require.Equal(t, parent.ID, secondCard.ParentID)
	require.Equal(t, "todo", firstCard.Status)
	require.Equal(t, "in_progress", secondCard.Status)

	require.NoError(t, sync.RunOnce(t.Context()))
	require.Len(t, mirror.issues, 3)
	require.Empty(t, mirror.updates)
}

func TestIssueOutsideParentCreationRangeIsSkipped(t *testing.T) {
	older := Topic{
		ID: "mass-t1", Title: "Old parent", Status: "active",
		CreatedAt: "2025-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000000Z",
	}
	issue := Issue{
		ID: "mass-t1-i1", TopicID: older.ID, Title: "New child", Status: "pending",
		CreatedAt: "2026-11-02T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000001Z",
	}
	core := &fakeCore{
		issues: []Issue{issue},
		issue:  map[string]Issue{issue.ID: issue},
		topic:  map[string]Topic{older.ID: older},
	}
	mirror := newFakeMirror()
	config := DefaultConfig()
	config.StateFile = filepath.Join(t.TempDir(), "state.json")
	config.TopicCreatedAtFrom = "2026-01-01T00:00:00Z"
	state, err := OpenState(config.StateFile, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, state.Close()) })

	require.NoError(t, New(config, state, core, mirror).RunOnce(t.Context()))
	require.Empty(t, mirror.issues)
	require.Equal(t, issue.UpdatedAt, state.IssueSince)
}

func TestIssueDescriptionDefaultsToWhitelistAndClearsStaleReport(t *testing.T) {
	issue := Issue{
		ID: "mass-t1-i1", TopicID: "mass-t1", Title: "Issue", Status: "blocked",
		Goal: "private goal", CreatedAt: "2026-11-02T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z",
		BlockerCount: 1,
		Blockers:     []IssueBlocker{{Kind: "human", Reason: "private blocker"}},
		LatestReport: &IssueReport{Kind: "progress", CreatedAt: "2026-12-01T01:00:00Z", Summary: "private report"},
	}
	config := DefaultConfig()
	description := (&Exporter{config: config}).issueDescription(issue)
	for _, fact := range []string{
		"源 ID: mass-t1-i1", "父 Topic ID: mass-t1", "Core 状态: blocked",
		"创建时间: 2026-11-02T00:00:00Z", "更新时间: 2026-12-01T00:00:00Z",
		"阻塞数量: 1", "最近 Report 类型: progress", "最近 Report 提交时间: 2026-12-01T01:00:00Z",
	} {
		require.Contains(t, description, fact)
	}
	require.NotContains(t, description, "private goal")
	require.NotContains(t, description, "private blocker")
	require.NotContains(t, description, "private report")
	require.NotContains(t, description, "目标摘要")
	require.NotContains(t, description, "阻塞摘要")
	require.NotContains(t, description, "Report 摘要")

	config.IncludeSummaries = true
	withSummary := (&Exporter{config: config}).issueDescription(issue)
	require.Contains(t, withSummary, "private goal")
	require.Contains(t, withSummary, "private blocker")
	require.Contains(t, withSummary, "private report")

	issue.LatestReport = nil
	withoutReport := (&Exporter{config: config}).issueDescription(issue)
	require.Contains(t, withoutReport, "最近 Report: 无")
	require.NotContains(t, withoutReport, "progress")
	require.NotContains(t, withoutReport, "private report")
}

func TestIssueSummaryOptInIsBounded(t *testing.T) {
	config := DefaultConfig()
	config.IncludeSummaries = true
	exporter := &Exporter{config: config}
	blockers := make([]IssueBlocker, 6)
	for index := range blockers {
		blockers[index] = IssueBlocker{Kind: "human", Reason: fmt.Sprintf("blocker-%d", index+1)}
	}
	blockers[0].Reason = strings.Repeat("阻", 500) + "truncated-blocker"
	issue := Issue{
		ID: "mass-t1-i1", TopicID: "mass-t1", Title: "Issue", Status: "active",
		Goal: strings.Repeat("字", 1000) + "truncated", CreatedAt: "2026-11-02T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z",
		Blockers:     blockers,
		BlockerCount: len(blockers),
		LatestReport: &IssueReport{Kind: "ready", CreatedAt: "2026-12-01T01:00:00Z", Summary: strings.Repeat("报", 1000) + "truncated"},
	}
	description := exporter.issueDescription(issue)
	require.Contains(t, description, strings.Repeat("字", 1000)+"…")
	require.Contains(t, description, strings.Repeat("阻", 500)+"…")
	require.Contains(t, description, strings.Repeat("报", 1000)+"…")
	require.Contains(t, description, "blocker-5")
	require.NotContains(t, description, "blocker-6")
	require.NotContains(t, description, "truncated-blocker")
	require.NotContains(t, description, "truncated")
}

func TestIssueReplayKeepsCursorAndManualFields(t *testing.T) {
	topic := Topic{
		ID: "mass-t1", Title: "Parent", Status: "active",
		CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000000Z",
	}
	first := Issue{
		ID: "mass-t1-i1", TopicID: topic.ID, Title: "First", Status: "pending",
		CreatedAt: "2026-11-02T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000001Z",
	}
	second := Issue{
		ID: "mass-t1-i2", TopicID: topic.ID, Title: "Second", Status: "pending",
		CreatedAt: "2026-11-03T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000002Z",
	}
	core := &fakeCore{
		issuePages: map[string]changePage[Issue]{
			"": {Items: []Issue{{ID: first.ID}, {ID: second.ID}}, UpdatedThrough: second.UpdatedAt},
		},
		issue: map[string]Issue{first.ID: first, second.ID: second},
		topic: map[string]Topic{topic.ID: topic},
	}
	mirror := newFakeMirror()
	mirror.createErrKeys = map[string]error{"mass/issue/mass-t1-i2": errors.New("receipt lost")}
	sync, state, config := testExporter(t, core, mirror)

	require.ErrorContains(t, sync.RunOnce(t.Context()), "receipt lost")
	require.Empty(t, state.IssueCursor)
	require.Empty(t, state.IssueUpper)
	require.Equal(t, initialSince, state.IssueSince)
	require.NotNil(t, state.Pending)
	require.Equal(t, "issue", state.Pending.Kind)
	require.Len(t, mirror.issues, 3)
	require.NoError(t, state.Close())
	reopened, err := OpenState(config.StateFile, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	sync = New(config, reopened, core, mirror)

	firstCard := issueByKey(t, mirror, "mass/issue/mass-t1-i1")
	manualBefore := maps.Clone(mirror.manual[firstCard.ID])
	updatedFirst := first
	updatedFirst.Title = "First after replay"
	core.issue[first.ID] = updatedFirst
	mirror.createErrKeys = nil

	require.NoError(t, sync.RunOnce(t.Context()))
	require.Nil(t, reopened.Pending)
	require.Equal(t, second.UpdatedAt, reopened.IssueSince)
	require.Empty(t, reopened.IssueCursor)
	require.Empty(t, reopened.IssueUpper)
	require.Len(t, mirror.issues, 3)
	require.Equal(t, "First after replay", mirror.issues[firstCard.ID].Title)
	require.Equal(t, manualBefore, mirror.manual[firstCard.ID])
}

func TestIssueStatusMapping(t *testing.T) {
	for input, expected := range map[string]string{
		"pending": "todo", "active": "in_progress", "blocked": "blocked",
		//nolint:misspell // Multica wire status.
		"completed": "done", "canceled": "cancelled",
	} {
		actual, err := issueStatus(input)
		require.NoError(t, err)
		require.Equal(t, expected, actual)
	}
}

func TestIssueStateFileStaysBounded(t *testing.T) {
	topic := Topic{
		ID: "mass-t1", Title: "Parent", Status: "active",
		CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000000Z",
	}
	core := &fakeCore{topic: map[string]Topic{topic.ID: topic}, issue: map[string]Issue{}}
	mirror := newFakeMirror()
	sync, state, config := testExporter(t, core, mirror)
	addIssues := func(start, count int) {
		for index := start; index < start+count; index++ {
			issue := Issue{
				ID: fmt.Sprintf("mass-t1-i%d", index), TopicID: topic.ID, Title: "Issue", Status: "pending",
				CreatedAt: "2026-11-02T00:00:00Z",
				UpdatedAt: time.Date(2026, 12, 2, 0, 0, index, 0, time.UTC).Format(time.RFC3339Nano),
			}
			core.issues = append(core.issues, issue)
			core.issue[issue.ID] = issue
		}
	}
	addIssues(1, 50)
	require.NoError(t, sync.RunOnce(t.Context()))
	before, err := os.ReadFile(config.StateFile)
	require.NoError(t, err)
	addIssues(51, 50)
	require.NoError(t, sync.RunOnce(t.Context()))
	after, err := os.ReadFile(config.StateFile)
	require.NoError(t, err)
	require.Len(t, after, len(before))
	require.Nil(t, state.Pending)
	require.NotContains(t, string(after), "mass-t")
}

func issueByKey(t *testing.T, mirror *fakeMirror, key string) *MirrorIssue {
	t.Helper()
	for _, issue := range mirror.issues {
		if issue.Metadata[sourceKeyMetadata] == key || hasDescriptionMarker(issue.Description, key) {
			return issue
		}
	}
	require.FailNow(t, "missing mirror issue", key)
	return nil
}

func TestTopicMirror(t *testing.T) {
	core := &fakeCore{
		topics: []Topic{{ID: "mass-t1", UpdatedAt: "2026-12-01T00:00:00.000000000Z"}},
		topic: map[string]Topic{"mass-t1": {
			ID: "mass-t1", Title: "Fix the bug", Status: "active",
			Goal: "Private goal", Description: "Private details",
			CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000000Z",
			PullRequests: []PullRequest{
				{CanonicalURL: "https://example.test/pr/1"},
				{CanonicalURL: "https://example.test/pr/1"},
				{CanonicalURL: "https://member@example.test/pr/2"},
				{CanonicalURL: "file:///private/pr"},
			},
		}},
	}
	mirror := newFakeMirror()
	sync, state, _ := testExporter(t, core, mirror)
	require.NoError(t, sync.RunOnce(t.Context()))
	require.Len(t, mirror.issues, 1)

	parent := mirror.issues["m-1"]
	require.Equal(t, "Fix the bug", parent.Title)
	require.Equal(t, "in_progress", parent.Status)
	require.Empty(t, parent.ParentID)
	require.Equal(t, `<!-- superagent-export:mass/topic/mass-t1 -->

**Superagent Topic** `+"`mass-t1`"+`

- Core 状态: active
- 创建时间: 2026-11-01T00:00:00Z
- 更新时间: 2026-12-01T00:00:00.000000000Z
- 详情: http://127.0.0.1:24370/console/topic?id=mass-t1

**Pull Requests**
- <https://example.test/pr/1>
`, parent.Description)
	require.Equal(t, map[string]any{
		sourceKeyMetadata: "mass/topic/mass-t1", sourceIDMetadata: "mass-t1", sourceKindMetadata: "topic",
		sourceTimeMetadata: "2026-12-01T00:00:00.000000000Z", coreMetadata: "mass",
	}, parent.Metadata)
	require.Equal(t, "2026-12-01T00:00:00.000000000Z", state.TopicSince)

	require.NoError(t, sync.RunOnce(t.Context()))
	require.Empty(t, mirror.updates)
	require.Len(t, mirror.metadata, 5)
}

func TestTopicUpdateReusesCard(t *testing.T) {
	core := &fakeCore{
		topics: []Topic{{ID: "mass-t1", UpdatedAt: "2026-12-01T00:00:00.000000000Z"}},
		topic: map[string]Topic{"mass-t1": {
			ID: "mass-t1", Title: "First", Status: "active",
			CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000000Z",
		}},
	}
	mirror := newFakeMirror()
	sync, _, _ := testExporter(t, core, mirror)
	require.NoError(t, sync.RunOnce(t.Context()))
	require.Len(t, mirror.issues, 1)

	core.topic["mass-t1"] = Topic{
		ID: "mass-t1", Title: "Second", Status: "completed",
		CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-02T00:00:00.000000000Z",
		PullRequests: []PullRequest{{CanonicalURL: "https://example.test/pr/2"}},
	}
	core.topics = []Topic{{ID: "mass-t1", UpdatedAt: "2026-12-02T00:00:00.000000000Z"}}
	require.NoError(t, sync.RunOnce(t.Context()))
	require.Len(t, mirror.issues, 1)
	require.Len(t, mirror.updates, 1)
	require.Equal(t, "Second", mirror.issues["m-1"].Title)
	require.Equal(t, "done", mirror.issues["m-1"].Status)
	require.Contains(t, mirror.issues["m-1"].Description, "https://example.test/pr/2")
	require.Equal(t, "2026-12-02T00:00:00.000000000Z", mirror.issues["m-1"].Metadata[sourceTimeMetadata])

	topic := core.topic["mass-t1"]
	//nolint:misspell // Multica wire status.
	for index, change := range []struct{ input, expected string }{{"canceled", "cancelled"}, {"active", "in_progress"}} {
		topic.Status = change.input
		topic.UpdatedAt = fmt.Sprintf("2026-12-0%dT00:00:00.000000000Z", index+3)
		core.topics = []Topic{{ID: topic.ID, UpdatedAt: topic.UpdatedAt}}
		core.topic[topic.ID] = topic
		require.NoError(t, sync.RunOnce(t.Context()))
		require.Len(t, mirror.issues, 1)
		require.Equal(t, change.expected, mirror.issues["m-1"].Status)
		require.Contains(t, mirror.issues["m-1"].Description, "https://example.test/pr/2")
	}
}

func TestCursorDoesNotAdvanceOnFailure(t *testing.T) {
	core := &fakeCore{
		topics: []Topic{{ID: "mass-t1", UpdatedAt: "2026-12-01T00:00:00.000000000Z"}},
		topic: map[string]Topic{"mass-t1": {
			ID: "mass-t1", Title: "First", Status: "active",
			CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000000Z",
		}},
	}
	mirror := newFakeMirror()
	sync, state, _ := testExporter(t, core, mirror)
	require.NoError(t, sync.RunOnce(t.Context()))
	before := state.TopicSince

	core.topics = []Topic{{ID: "mass-t1", UpdatedAt: "2026-12-02T00:00:00.000000000Z"}}
	core.topic["mass-t1"] = Topic{
		ID: "mass-t1", Title: "Second", Status: "active",
		CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-02T00:00:00.000000000Z",
	}
	mirror.updateErr = errors.New("temporary")
	require.Error(t, sync.RunOnce(t.Context()))
	require.Equal(t, before, state.TopicSince)

	mirror.updateErr = nil
	mirror.updateWithoutEffect = true
	require.ErrorContains(t, sync.RunOnce(t.Context()), "readback differs")
	require.Equal(t, before, state.TopicSince)

	mirror.updateWithoutEffect = false
	require.NoError(t, sync.RunOnce(t.Context()))
	require.Equal(t, "2026-12-02T00:00:00.000000000Z", state.TopicSince)
}

func TestPendingCreateRecoversByDescriptionMarker(t *testing.T) {
	core := &fakeCore{
		topics: []Topic{{ID: "mass-t1", UpdatedAt: "2026-12-01T00:00:00.000000000Z"}},
		topic: map[string]Topic{"mass-t1": {
			ID: "mass-t1", Title: "First", Status: "active",
			CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000000Z",
		}},
	}
	mirror := newFakeMirror()
	sync, state, config := testExporter(t, core, mirror)
	mirror.createErr = errors.New("receipt lost")
	require.Error(t, sync.RunOnce(t.Context()))
	require.Equal(t, pendingPhaseCreate, state.Pending.Phase)
	require.Len(t, mirror.issues, 1)
	require.Equal(t, initialSince, state.TopicSince)

	require.NoError(t, state.Close())
	reopened, err := OpenState(config.StateFile, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	sync = New(config, reopened, core, mirror)

	mirror.createErr = nil
	mirror.hideCreated = true
	require.ErrorContains(t, sync.RunOnce(t.Context()), "no confirmed result")
	require.Equal(t, pendingPhaseCreate, reopened.Pending.Phase)
	require.Equal(t, initialSince, reopened.TopicSince)
	require.Equal(t, 1, mirror.nextID)

	mirror.hideCreated = false
	require.NoError(t, sync.RunOnce(t.Context()))
	require.Nil(t, reopened.Pending)
	require.Len(t, mirror.issues, 1)
	require.Equal(t, "mass/topic/mass-t1", mirror.issues["m-1"].Metadata[sourceKeyMetadata])
}

func TestTopicCheckpointWaitsForMetadata(t *testing.T) {
	topic := Topic{
		ID: "mass-t1", Title: "First", Status: "active",
		CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00.000000000Z",
	}
	core := &fakeCore{
		pages: map[string]changePage[Topic]{
			"":       {Items: []Topic{topic}, NextCursor: "page-2", UpdatedThrough: topic.UpdatedAt},
			"page-2": {Items: []Topic{topic}, UpdatedThrough: topic.UpdatedAt},
		},
		topic: map[string]Topic{topic.ID: topic},
	}
	mirror := newFakeMirror()
	sync, state, config := testExporter(t, core, mirror)

	mirror.metadataErr = errors.New("interrupted before metadata")
	require.ErrorContains(t, sync.RunOnce(t.Context()), "interrupted before metadata")
	require.Equal(t, pendingPhaseMetadata, state.Pending.Phase)
	require.Equal(t, initialSince, state.TopicSince)
	require.Empty(t, state.TopicCursor)
	require.Len(t, mirror.issues, 1)
	require.Empty(t, mirror.issues["m-1"].Metadata)

	require.NoError(t, state.Close())
	reopened, err := OpenState(config.StateFile, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.Equal(t, pendingPhaseMetadata, reopened.Pending.Phase)

	mirror.metadataErr = nil
	require.NoError(t, New(config, reopened, core, mirror).RunOnce(t.Context()))
	require.Nil(t, reopened.Pending)
	require.Equal(t, topic.UpdatedAt, reopened.TopicSince)
	require.Empty(t, reopened.TopicCursor)
	require.Empty(t, reopened.TopicUpper)
	require.Len(t, mirror.issues, 1)
	require.Len(t, mirror.metadata, 5)
	require.Empty(t, mirror.updates)
}

func TestTopicPageCheckpointResumesAfterReadFailure(t *testing.T) {
	first := Topic{ID: "mass-t1", Title: "First", Status: "active", CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z"}
	second := Topic{ID: "mass-t2", Title: "Second", Status: "active", CreatedAt: "2026-11-02T00:00:00Z", UpdatedAt: "2026-12-02T00:00:00Z"}
	core := &fakeCore{
		pages: map[string]changePage[Topic]{
			"":       {Items: []Topic{first}, NextCursor: "page-2", UpdatedThrough: second.UpdatedAt},
			"page-2": {Items: []Topic{second}, UpdatedThrough: second.UpdatedAt},
		},
		topic: map[string]Topic{first.ID: first},
	}
	mirror := newFakeMirror()
	sync, state, config := testExporter(t, core, mirror)
	require.ErrorContains(t, sync.RunOnce(t.Context()), "topic not found")
	require.Equal(t, initialSince, state.TopicSince)
	require.Equal(t, "page-2", state.TopicCursor)
	require.Equal(t, second.UpdatedAt, state.TopicUpper)
	require.Len(t, mirror.issues, 1)

	require.NoError(t, state.Close())
	reopened, err := OpenState(config.StateFile, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	core.topic[second.ID] = second
	require.NoError(t, New(config, reopened, core, mirror).RunOnce(t.Context()))
	require.Equal(t, []string{"", "page-2", "page-2"}, core.requested)
	require.Equal(t, second.UpdatedAt, reopened.TopicSince)
	require.Empty(t, reopened.TopicCursor)
	require.Empty(t, reopened.TopicUpper)
	require.Len(t, mirror.issues, 2)

	core.pages[""] = changePage[Topic]{UpdatedThrough: first.UpdatedAt}
	require.ErrorContains(t, New(config, reopened, core, mirror).RunOnce(t.Context()), "older than the saved checkpoint")
	require.Equal(t, second.UpdatedAt, reopened.TopicSince)
}

func TestTopicSummaryOptInUsesBoundedGoal(t *testing.T) {
	config := DefaultConfig()
	config.IncludeSummaries = true
	exporter := &Exporter{config: config}
	prefix := strings.Repeat("字", 1000)
	description := exporter.topicDescription(Topic{ID: "topic", Goal: prefix + "truncated", Description: "details"})
	require.Contains(t, description, prefix+"…")
	require.NotContains(t, description, "truncated")
	require.NotContains(t, description, "details")
}

func TestTopicStateBindsTargetAndFilterAndStaysBounded(t *testing.T) {
	core := &fakeCore{topic: map[string]Topic{}}
	mirror := newFakeMirror()
	config := DefaultConfig()
	config.StateFile = filepath.Join(t.TempDir(), "state.json")
	config.TopicCreatedAtFrom = "2026-12-01T08:00:00+08:00"
	state, err := OpenState(config.StateFile, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, state.Close()) })
	_, err = OpenState(config.StateFile, config)
	require.ErrorContains(t, err, "another exporter owns")

	older := Topic{ID: "older", Title: "Older", Status: "active", CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:01Z"}
	core.topics = []Topic{older}
	core.topic[older.ID] = older
	sync := New(config, state, core, mirror)
	require.NoError(t, sync.RunOnce(t.Context()))
	require.Empty(t, mirror.issues)
	require.Equal(t, older.UpdatedAt, state.TopicSince)
	before, err := os.ReadFile(config.StateFile)
	require.NoError(t, err)

	core.topics = nil
	for index := range 100 {
		topic := Topic{
			ID: fmt.Sprintf("mass-t%d", index), Title: "Mirror", Status: "active",
			CreatedAt: "2026-12-01T00:00:00Z",
			UpdatedAt: time.Date(2026, 12, 2, 0, 0, index, 0, time.UTC).Format(time.RFC3339),
		}
		core.topics = append(core.topics, topic)
		core.topic[topic.ID] = topic
	}
	require.NoError(t, sync.RunOnce(t.Context()))
	require.Len(t, mirror.issues, 100)
	after, err := os.ReadFile(config.StateFile)
	require.NoError(t, err)
	require.Len(t, after, len(before))
	require.NotContains(t, string(after), "mass-t")

	mirror.target.ProjectID = "c6e56aba-198e-4fc7-ab43-90410754179b"
	require.ErrorContains(t, sync.RunOnce(t.Context()), "different Multica target")
	require.NoError(t, state.Close())
	config.TopicCreatedAtFrom = "2026-12-02T08:00:00+08:00"
	_, err = OpenState(config.StateFile, config)
	require.ErrorContains(t, err, "different Topic filter")
}
