package exporter

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/exporter/mirror"
	"github.com/zoumo/mass/superagent/internal/corefixture"
)

const (
	fixtureParent = "mass-t1"
	fixtureFirst  = "mass-t1-i1"
	fixtureSecond = "mass-t1-i2"
	fixtureOther  = "mass-t2-i1"
	fixtureThird  = "mass-t3-i1"
	firstTime     = "2026-02-01T00:00:00.000000000Z"
	outsideTime   = "2025-02-01T00:00:00.000000000Z"
)

type exportProcess struct {
	binary               string
	target               string
	configPath           string
	multicaPath          string
	admin                string
	config               Config
	source               *sql.DB
	rejectMeta           atomic.Bool
	dropMetaBeforeCommit atomic.Bool
}

func newExportProcess(t *testing.T) *exportProcess {
	t.Helper()
	core := corefixture.New(t)
	initial := core.Start()
	dir := t.TempDir()
	binary := filepath.Join(dir, "superagent-exporter")
	build := exec.CommandContext(t.Context(), "go", "build", "-race", "-o", binary, "github.com/zoumo/mass/cmd/superagent-exporter")
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)
	adminPath := filepath.Join(core.Data, "credentials", "admin.token")
	token, err := os.ReadFile(adminPath)
	require.NoError(t, err)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(core.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)

	mockCLI, err := os.Executable()
	require.NoError(t, err)
	f := &exportProcess{
		binary: binary, configPath: filepath.Join(dir, "config.json"), multicaPath: filepath.Join(dir, "multica.json"),
		admin: strings.TrimSpace(string(token)), source: db,
	}
	f.config = DefaultConfig()
	f.config.OperatorTokenFile = adminPath
	f.config.StateFile = filepath.Join(dir, "state.sqlite")
	f.config.LegacyStateFile = filepath.Join(dir, "state.json")
	f.config.TopicCreatedAtFrom = "2026-01-01T00:00:00Z"
	f.config.PageSize = 1
	f.config.Multica = mirror.Config{
		Binary: mockCLI, ServerURL: "https://multica.example.test",
		Workspace: "fixture", Project: "mass", NoteSupportVerified: true,
	}

	initial.Stop(t, false)
	// Restart the Core on its own data before the exporter starts, as in a
	// deployment with existing Topic and Issue history.
	f.seed(t)
	process := core.Start()
	f.target = process.Endpoint
	target, err := url.Parse(process.Endpoint)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
		},
	}
	proxy.ModifyResponse = func(response *http.Response) error {
		request := response.Request
		if request.Method == http.MethodPut && strings.HasSuffix(request.URL.Path, "/issues/"+fixtureFirst+"/meta/multica") &&
			response.StatusCode == http.StatusNoContent && f.rejectMeta.CompareAndSwap(true, false) {
			// Core already saved the body. Simulate losing the successful
			// response so only readback can settle the write.
			response.StatusCode = http.StatusServiceUnavailable
			response.Status = "503 Service Unavailable"
			_ = response.Body.Close()
			response.Body = io.NopCloser(strings.NewReader(""))
			response.ContentLength = 0
		}
		return nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPut && strings.HasSuffix(request.URL.Path, "/issues/"+fixtureFirst+"/meta/multica") &&
			f.dropMetaBeforeCommit.CompareAndSwap(true, false) {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(writer, request)
	}))
	t.Cleanup(server.Close)
	f.config.CoreEndpoint = server.URL
	return f
}

func (f *exportProcess) seed(t *testing.T) {
	t.Helper()
	for index, created := range []string{firstTime, firstTime, outsideTime} {
		id := fmt.Sprintf("mass-t%d", index+1)
		raw, err := json.Marshal(mirror.Topic{
			ID: id, Title: "Topic " + id, Status: "active", Revision: 1, CreatedAt: created, UpdatedAt: firstTime,
			Goal: "Topic goal", Description: "Topic description",
		})
		require.NoError(t, err)
		_, err = f.source.ExecContext(t.Context(), `INSERT INTO topics(seq,created_at,updated_at,body,creation_key,creation_digest)
VALUES(?,?,?,?,?,?)`, index+1, created, firstTime, raw, id, "")
		require.NoError(t, err)
	}
	for _, issue := range []struct {
		topic, id, title string
		number           int
		reports          []mirror.Report
	}{
		{fixtureParent, fixtureFirst, "Issue one", 1, []mirror.Report{report("r1"), report("r2")}},
		{fixtureParent, fixtureSecond, "Issue two", 2, nil},
		{"mass-t2", fixtureOther, "Other Issue", 1, nil},
		{"mass-t3", fixtureThird, "Outside Issue", 1, nil},
	} {
		reports := issue.reports
		if reports == nil {
			reports = []mirror.Report{}
		}
		raw, err := json.Marshal(mirror.Issue{
			ID: issue.id, Title: issue.title, Status: "pending", Revision: 1, CreatedAt: firstTime, UpdatedAt: firstTime,
			TopicID: issue.topic, Goal: "Issue goal", GoalRevision: 1, Reports: reports,
		})
		require.NoError(t, err)
		_, err = f.source.ExecContext(t.Context(), `INSERT INTO issues(topic_id,number,created_at,updated_at,body,creation_key,creation_digest)
VALUES(?,?,?,?,?,?,?)`, issue.topic, issue.number, firstTime, firstTime, raw, issue.id, "")
		require.NoError(t, err)
	}
}

func report(id string) mirror.Report {
	return mirror.Report{ID: id, Kind: "progress", Summary: "Report " + id, CreatedAt: firstTime, GoalRevision: 1}
}

func (f *exportProcess) run(t *testing.T, want ...string) fixtureMultica {
	t.Helper()
	raw, err := json.Marshal(f.config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(f.configPath, raw, 0o600))

	cmd := exec.CommandContext(t.Context(), f.binary, "run", "--config", f.configPath, "--once")
	cmd.Env = append(os.Environ(), fixtureCLIEnv+"="+f.multicaPath, "GORACE=atexit_sleep_ms=0")
	output, err := cmd.CombinedOutput()
	if len(want) == 0 {
		require.NoError(t, err, "%s", output)
	} else {
		require.Error(t, err, "%s", output)
		for _, part := range want {
			require.Contains(t, string(output), part)
		}
	}
	require.NotContains(t, string(output), f.admin)
	state, err := loadMulticaFixture(f.multicaPath)
	require.NoError(t, err)
	return state
}

func (f *exportProcess) retryNow(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", f.config.StateFile)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.ExecContext(t.Context(), "UPDATE candidate SET ready_at = 0")
	require.NoError(t, err)
}

func (f *exportProcess) checkBinding(t *testing.T, key CandidateKey, cardID, reportID string) {
	t.Helper()
	path := resourcePath(key) + "/meta/" + multicaNamespace
	status, body := corefixture.Request(t, http.MethodGet, f.target, path, f.admin, nil)
	require.Equal(t, http.StatusOK, status, "%s", body)
	expected := map[string]string{}
	if cardID != "" {
		expected["issueId"] = cardID
	}
	if reportID != "" {
		expected["lastPublishedReportId"] = reportID
	}
	raw, err := json.Marshal(expected)
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(body))
}

func (f *exportProcess) patchSource(t *testing.T, table, id, stamp, jsonPatch string) {
	t.Helper()
	// Only the fixed fixture table names are passed here.
	result, err := f.source.ExecContext(t.Context(),
		"UPDATE "+table+" SET body = json_patch(body, ?), updated_at = ? WHERE id = ?", jsonPatch, stamp, id)
	require.NoError(t, err)
	count, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
}

func fixtureByTitle(t *testing.T, state fixtureMultica, title string) *fixtureCard {
	t.Helper()
	var match *fixtureCard
	for _, card := range state.Cards {
		if card.Title == title {
			require.Nil(t, match, "duplicate card for %s", title)
			match = card
		}
	}
	require.NotNil(t, match, "missing card for %s", title)
	return match
}

func assertReportNotes(t *testing.T, card *fixtureCard, ids ...string) {
	t.Helper()
	require.Len(t, card.Notes, len(ids))
	for index, id := range ids {
		note := card.Notes[index]
		require.Equal(t, card.ID, note.IssueID)
		require.True(t, strings.HasPrefix(note.Content, "/note\n\n<!-- superagent-report:"+id+" -->\n"), note.Content)
		require.Contains(t, note.Content, "Report "+id)
	}
}

func TestExporterProcessRecovery(t *testing.T) {
	f := newExportProcess(t)
	parentKey := CandidateKey{Kind: TopicCandidate, ID: fixtureParent}
	firstKey := CandidateKey{Kind: IssueCandidate, ID: fixtureFirst}
	secondKey := CandidateKey{Kind: IssueCandidate, ID: fixtureSecond}
	sourceKey := mirror.SourceKey("mass", TopicCandidate, fixtureParent)
	legacyJSON := fmt.Sprintf(`{"version":2,"coreId":"mass","topicCreatedAtFrom":"2026-01-01T00:00:00Z",
		"target":{"workspaceId":%q,"projectId":%q},"pending":{"key":%q,"kind":"topic","phase":"metadata"}}`,
		testWorkspaceID, testProjectID, sourceKey)
	require.NoError(t, os.WriteFile(f.config.LegacyStateFile, []byte(legacyJSON), 0o600))
	blockedTopic := CandidateKey{Kind: TopicCandidate, ID: "mass-t2"}
	status, body := corefixture.Request(t, http.MethodPut, f.target, resourcePath(blockedTopic)+"/meta/multica", f.admin,
		multicaBinding{IssueID: testBlockedCard})
	require.Equal(t, http.StatusNoContent, status, "%s", body)

	legacy := &fixtureCard{
		ID: testLegacyCard, WorkspaceID: testWorkspaceID, ProjectID: testProjectID,
		Metadata: map[string]any{"superagent_export_key": sourceKey},
		Assignee: "human-owner", Labels: []string{"human-label"},
		Notes: []fixtureComment{{ID: "existing", Content: "human comment"}},
	}
	blocked := &fixtureCard{ID: testBlockedCard, WorkspaceID: testWorkspaceID, ProjectID: testProjectID}
	require.NoError(t, saveMulticaFixture(f.multicaPath, fixtureMultica{
		Cards:  map[string]*fixtureCard{testLegacyCard: legacy, testBlockedCard: blocked},
		Denied: testBlockedCard, LoseCreate: "Issue two", LoseComment: true,
	}))

	state := f.run(t, "publish_report", "create_card", "parent_pending", "multica_command")
	first := fixtureByTitle(t, state, "Issue one")
	second := fixtureByTitle(t, state, "Issue two")
	require.Equal(t, testLegacyCard, first.ParentID)
	require.Equal(t, testLegacyCard, second.ParentID)
	require.Contains(t, first.Description, "Issue goal")
	require.Equal(t, "todo", first.Status)
	assertReportNotes(t, first, "r1")
	f.checkBinding(t, parentKey, testLegacyCard, "")
	f.checkBinding(t, firstKey, first.ID, "")
	f.checkBinding(t, secondKey, "", "")
	f.checkBinding(t, blockedTopic, testBlockedCard, "")
	f.checkBinding(t, CandidateKey{Kind: IssueCandidate, ID: fixtureOther}, "", "")
	require.Len(t, state.Cards, 4)

	// Recover the committed comment and card from exact markers. Lose the
	// first successful meta response, then settle it by a Core read on restart.
	f.rejectMeta.Store(true)
	// Lack of a definite marker match keeps the unknown create pending.
	state.HideFromList = second.ID
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	f.retryNow(t)
	state = f.run(t, "write_report_meta", "core_http", "find_card", "unconfirmed_write")
	first = fixtureByTitle(t, state, "Issue one")
	assertReportNotes(t, first, "r1")
	f.checkBinding(t, firstKey, first.ID, "r1")
	f.checkBinding(t, secondKey, "", "")
	require.Len(t, state.Cards, 4)
	state.HideFromList = ""
	state.Cards[testBlockedCard].ProjectID = testOtherProject
	state.Denied = ""
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))

	f.retryNow(t)
	state = f.run(t, "multica_target")
	first = fixtureByTitle(t, state, "Issue one")
	assertReportNotes(t, first, "r1", "r2")
	require.Empty(t, state.Cards[testBlockedCard].Title, "out-of-project card must not be updated")
	f.checkBinding(t, firstKey, first.ID, "r2")
	f.checkBinding(t, secondKey, second.ID, "")
	state.Cards[testBlockedCard].ProjectID = testProjectID
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	f.retryNow(t)
	state = f.run(t)
	require.Len(t, state.Cards, 5)
	require.Equal(t, testBlockedCard, fixtureByTitle(t, state, "Other Issue").ParentID)
	require.Equal(t, legacy.Assignee, state.Cards[testLegacyCard].Assignee)
	require.Equal(t, legacy.Labels, state.Cards[testLegacyCard].Labels)
	require.Equal(t, legacy.Notes, state.Cards[testLegacyCard].Notes)
	raw, err := os.ReadFile(f.config.LegacyStateFile)
	require.NoError(t, err)
	require.True(t, bytes.Equal([]byte(legacyJSON), raw), "legacy file bytes changed")

	const incrementalTime = "2026-03-01T00:00:00.000000000Z"
	reports, err := json.Marshal([]mirror.Report{report("r1"), report("r2"), report("r3")})
	require.NoError(t, err)
	f.patchSource(t, "issues", fixtureFirst, incrementalTime,
		fmt.Sprintf(`{"status":"active","updatedAt":%q,"reports":%s}`, incrementalTime, reports))
	f.patchSource(t, "issues", fixtureSecond, incrementalTime,
		fmt.Sprintf(`{"status":"completed","updatedAt":%q,"completion":{"reason":"Verified"}}`, incrementalTime))
	f.config.Multica.NoteSupportVerified = false
	state = f.run(t, "silent_notes_unverified")
	first = fixtureByTitle(t, state, "Issue one")
	assertReportNotes(t, first, "r1", "r2")
	require.Equal(t, "in_progress", first.Status)
	second = fixtureByTitle(t, state, "Issue two")
	require.Equal(t, "done", second.Status)
	require.Contains(t, second.Description, "Verified")
	f.config.Multica.NoteSupportVerified = true
	f.dropMetaBeforeCommit.Store(true)
	f.retryNow(t)
	state = f.run(t, "write_report_meta", "core_http")
	first = fixtureByTitle(t, state, "Issue one")
	assertReportNotes(t, first, "r1", "r2", "r3")
	f.checkBinding(t, firstKey, first.ID, "r2")
	f.retryNow(t)
	state = f.run(t)
	first = fixtureByTitle(t, state, "Issue one")
	assertReportNotes(t, first, "r1", "r2", "r3")
	f.checkBinding(t, firstKey, first.ID, "r3")

	// Delete a parent and its first child. Touch only the Topic so both
	// children rely on the parent-rebuild queue path, including its second page.
	delete(state.Cards, testLegacyCard)
	delete(state.Cards, first.ID)
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	const rebuildTime = "2026-04-01T00:00:00.000000000Z"
	f.patchSource(t, "topics", fixtureParent, rebuildTime, fmt.Sprintf(`{"updatedAt":%q}`, rebuildTime))
	state = f.run(t)
	rebuilt := fixtureByTitle(t, state, "Topic mass-t1")
	rebuiltFirst := fixtureByTitle(t, state, "Issue one")
	require.NotEqual(t, testLegacyCard, rebuilt.ID)
	require.NotEqual(t, first.ID, rebuiltFirst.ID)
	require.Equal(t, rebuilt.ID, rebuiltFirst.ParentID)
	secondAfter := fixtureByTitle(t, state, "Issue two")
	require.Equal(t, second.ID, secondAfter.ID)
	require.Equal(t, rebuilt.ID, secondAfter.ParentID)
	assertReportNotes(t, rebuiltFirst, "r1", "r2", "r3")
	f.checkBinding(t, parentKey, rebuilt.ID, "")
	f.checkBinding(t, firstKey, rebuiltFirst.ID, "r3")
	f.checkBinding(t, secondKey, second.ID, "")
	f.checkBinding(t, CandidateKey{Kind: IssueCandidate, ID: fixtureThird}, "", "")
	rerun := f.run(t)
	require.Equal(t, state.Cards, rerun.Cards)
	require.Equal(t, [][]string{
		{"workspace", "get", "fixture", "--output", "json"},
		{"project", "list", "--output", "json"},
		{"project", "get", testProjectID, "--output", "json"},
	}, rerun.Calls[len(state.Calls):])
}
