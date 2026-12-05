package exporter

import (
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
	fixtureParent = "mass-i1"
	fixtureFirst  = "mass-i1-t1"
	fixtureSecond = "mass-i1-t2"
	fixtureOther  = "mass-i2-t1"
	fixtureThird  = "mass-i3-t1"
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
	f.config.CoreID = "fresh-core"
	f.config.OperatorTokenFile = adminPath
	f.config.StateFile = filepath.Join(dir, "state.sqlite")
	f.config.IssueCreatedAtFrom = "2026-01-01T00:00:00Z"
	f.config.PageSize = 1
	f.config.Multica = mirror.Config{
		Binary: mockCLI, ServerURL: "https://multica.example.test",
		Workspace: "fixture", Project: "mass", NoteSupportVerified: true,
	}

	initial.Stop(t, false)
	// Seed the exact #105 Issue/Ticket layout before exercising the real
	// Core process upgrade. Leave both parent and child timestamps tied.
	_, err = db.ExecContext(t.Context(), `
DROP INDEX issues_updated_at;
DROP INDEX tickets_updated_at;
ALTER TABLE issues DROP COLUMN updated_at;
ALTER TABLE issues DROP COLUMN meta;
ALTER TABLE tickets DROP COLUMN updated_at;
ALTER TABLE tickets DROP COLUMN meta;
PRAGMA user_version=32;`)
	require.NoError(t, err)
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
		if request.Method == http.MethodPut && strings.HasSuffix(request.URL.Path, "/tickets/"+fixtureFirst+"/meta/multica") &&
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
		if request.Method == http.MethodPut && strings.HasSuffix(request.URL.Path, "/tickets/"+fixtureFirst+"/meta/multica") &&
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
		id := fmt.Sprintf("mass-i%d", index+1)
		raw, err := json.Marshal(mirror.Issue{
			ID: id, Title: "Issue " + id, Status: "active", Revision: 1, CreatedAt: created, UpdatedAt: firstTime,
			Goal: "Issue goal", Description: "Issue description",
		})
		require.NoError(t, err)
		_, err = f.source.ExecContext(t.Context(), `INSERT INTO issues(seq,created_at,body,creation_key,creation_digest)
VALUES(?,?,?,?,?)`, index+1, created, raw, id, "")
		require.NoError(t, err)
	}
	for _, ticket := range []struct {
		issue, id, title string
		number           int
		reports          []mirror.Report
	}{
		{fixtureParent, fixtureFirst, "Ticket one", 1, []mirror.Report{report("r1"), report("r2")}},
		{fixtureParent, fixtureSecond, "Ticket two", 2, nil},
		{"mass-i2", fixtureOther, "Other Ticket", 1, nil},
		{"mass-i3", fixtureThird, "Outside Ticket", 1, nil},
	} {
		reports := ticket.reports
		if reports == nil {
			reports = []mirror.Report{}
		}
		raw, err := json.Marshal(mirror.Ticket{
			ID: ticket.id, Title: ticket.title, Status: "pending", Revision: 1, CreatedAt: firstTime, UpdatedAt: firstTime,
			IssueID: ticket.issue, Goal: "Ticket goal", GoalRevision: 1, Reports: reports,
		})
		require.NoError(t, err)
		_, err = f.source.ExecContext(t.Context(), `INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
VALUES(?,?,?,?,?,?)`, ticket.issue, ticket.number, firstTime, raw, ticket.id, "")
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
	parentKey := CandidateKey{Kind: IssueCandidate, ID: fixtureParent}
	firstKey := CandidateKey{Kind: TicketCandidate, ID: fixtureFirst}
	secondKey := CandidateKey{Kind: TicketCandidate, ID: fixtureSecond}
	blockedIssue := CandidateKey{Kind: IssueCandidate, ID: "mass-i2"}
	status, body := corefixture.Request(t, http.MethodPut, f.target, resourcePath(blockedIssue)+"/meta/multica", f.admin,
		multicaBinding{IssueID: testBlockedCard})
	require.Equal(t, http.StatusNoContent, status, "%s", body)

	legacy := &fixtureCard{
		ID: testLegacyCard, WorkspaceID: testWorkspaceID, ProjectID: testProjectID,
		Description: "<!-- superagent-export:mass/issue/mass-t1-i1 -->",
		Metadata:    map[string]any{"superagent_export_key": "mass/issue/mass-t1-i1"},
		Assignee:    "human-owner", Labels: []string{"human-label"},
		Notes: []fixtureComment{{ID: "existing", Content: "human comment"}},
	}
	blocked := &fixtureCard{
		ID: testBlockedCard, WorkspaceID: testWorkspaceID, ProjectID: testProjectID,
		Description: "<!-- superagent-export:" + mirror.SourceKey(f.config.CoreID, IssueCandidate, blockedIssue.ID) + " -->",
	}
	require.NoError(t, saveMulticaFixture(f.multicaPath, fixtureMultica{
		Cards:  map[string]*fixtureCard{testLegacyCard: legacy, testBlockedCard: blocked},
		Denied: testBlockedCard, LoseCreate: "Ticket two", LoseComment: true,
	}))

	t.Run("old local state stays untouched", func(t *testing.T) {
		fresh := f.config.StateFile
		defer func() { f.config.StateFile = fresh }()
		dir := t.TempDir()
		jsonPath := filepath.Join(dir, "state.json")
		require.NoError(t, os.WriteFile(jsonPath, []byte(fmt.Sprintf(`{"version":2,"coreId":"fresh-core","pending":{"key":%q,"kind":"issue","phase":"create"}}`, strings.Join([]string{"fresh-core", "issue", "mass-t1-i1"}, "/"))), 0o600))
		sqlPath := filepath.Join(dir, "state.sqlite")
		old, err := sql.Open("sqlite", sqlPath)
		require.NoError(t, err)
		_, err = old.ExecContext(t.Context(), `
CREATE TABLE candidate(kind TEXT, source_id TEXT, intent_kind TEXT, intent_phase TEXT, claim TEXT);
INSERT INTO candidate VALUES('issue','mass-t1-i1','card','result_unknown','old-claim');`)
		require.NoError(t, err)
		require.NoError(t, old.Close())
		for _, path := range []string{jsonPath, sqlPath} {
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			f.config.StateFile = path
			state := f.run(t, "unsupported exporter state", "new stateFile and coreId")
			require.Empty(t, state.Calls)
			require.Equal(t, legacy, state.Cards[testLegacyCard])
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.NoFileExists(t, path+".lock")
		}
	})

	state := f.run(t, "publish_report", "create_card", "parent_pending", "multica_command")
	first := fixtureByTitle(t, state, "Ticket one")
	second := fixtureByTitle(t, state, "Ticket two")
	parent := fixtureByTitle(t, state, "Issue mass-i1")
	require.Equal(t, parent.ID, first.ParentID)
	require.Equal(t, parent.ID, second.ParentID)
	require.Contains(t, first.Description, "Ticket goal")
	require.Equal(t, "todo", first.Status)
	assertReportNotes(t, first, "r1")
	f.checkBinding(t, parentKey, parent.ID, "")
	f.checkBinding(t, firstKey, first.ID, "")
	f.checkBinding(t, secondKey, "", "")
	f.checkBinding(t, blockedIssue, testBlockedCard, "")
	f.checkBinding(t, CandidateKey{Kind: TicketCandidate, ID: fixtureOther}, "", "")
	require.Len(t, state.Cards, 5)

	// Recover the committed comment and card from exact markers. Lose the
	// first successful meta response, then settle it by a Core read on restart.
	f.rejectMeta.Store(true)
	// Lack of a definite marker match keeps the unknown create pending.
	state.HideFromList = second.ID
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	f.retryNow(t)
	state = f.run(t, "write_report_meta", "core_http", "find_card", "unconfirmed_write")
	first = fixtureByTitle(t, state, "Ticket one")
	assertReportNotes(t, first, "r1")
	f.checkBinding(t, firstKey, first.ID, "r1")
	f.checkBinding(t, secondKey, "", "")
	require.Len(t, state.Cards, 5)
	state.HideFromList = ""
	state.Cards[testBlockedCard].ProjectID = testOtherProject
	state.Denied = ""
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))

	f.retryNow(t)
	state = f.run(t, "multica_target")
	first = fixtureByTitle(t, state, "Ticket one")
	assertReportNotes(t, first, "r1", "r2")
	require.Empty(t, state.Cards[testBlockedCard].Title, "out-of-project card must not be updated")
	f.checkBinding(t, firstKey, first.ID, "r2")
	f.checkBinding(t, secondKey, second.ID, "")
	state.Cards[testBlockedCard].ProjectID = testProjectID
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	f.retryNow(t)
	state = f.run(t)
	require.Len(t, state.Cards, 6)
	require.Equal(t, testBlockedCard, fixtureByTitle(t, state, "Other Ticket").ParentID)
	require.Equal(t, legacy.Assignee, state.Cards[testLegacyCard].Assignee)
	require.Equal(t, legacy.Labels, state.Cards[testLegacyCard].Labels)
	require.Equal(t, legacy.Notes, state.Cards[testLegacyCard].Notes)
	require.Equal(t, legacy, state.Cards[testLegacyCard], "old-model card must be untouched")

	const incrementalTime = "2026-03-01T00:00:00.000000000Z"
	f.patchSource(t, "issues", fixtureParent, incrementalTime,
		fmt.Sprintf(`{"description":"Updated parent description","updatedAt":%q}`, incrementalTime))
	reports, err := json.Marshal([]mirror.Report{report("r1"), report("r2"), report("r3")})
	require.NoError(t, err)
	f.patchSource(t, "tickets", fixtureFirst, incrementalTime,
		fmt.Sprintf(`{"status":"active","updatedAt":%q,"reports":%s}`, incrementalTime, reports))
	f.patchSource(t, "tickets", fixtureSecond, incrementalTime,
		fmt.Sprintf(`{"status":"completed","updatedAt":%q,"completion":{"reason":"Verified"}}`, incrementalTime))
	f.config.Multica.NoteSupportVerified = false
	state = f.run(t, "silent_notes_unverified")
	require.Contains(t, state.Cards[parent.ID].Description, "Updated parent description")
	first = fixtureByTitle(t, state, "Ticket one")
	assertReportNotes(t, first, "r1", "r2")
	require.Equal(t, "in_progress", first.Status)
	second = fixtureByTitle(t, state, "Ticket two")
	require.Equal(t, "done", second.Status)
	require.Contains(t, second.Description, "Verified")
	f.config.Multica.NoteSupportVerified = true
	f.dropMetaBeforeCommit.Store(true)
	f.retryNow(t)
	state = f.run(t, "write_report_meta", "core_http")
	first = fixtureByTitle(t, state, "Ticket one")
	assertReportNotes(t, first, "r1", "r2", "r3")
	f.checkBinding(t, firstKey, first.ID, "r2")
	f.retryNow(t)
	state = f.run(t)
	first = fixtureByTitle(t, state, "Ticket one")
	assertReportNotes(t, first, "r1", "r2", "r3")
	f.checkBinding(t, firstKey, first.ID, "r3")

	// Delete a parent and its first child. Touch only the Issue so both
	// children rely on the parent-rebuild queue path, including its second page.
	delete(state.Cards, parent.ID)
	delete(state.Cards, first.ID)
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	const rebuildTime = "2026-04-01T00:00:00.000000000Z"
	f.patchSource(t, "issues", fixtureParent, rebuildTime, fmt.Sprintf(`{"updatedAt":%q}`, rebuildTime))
	state = f.run(t)
	rebuilt := fixtureByTitle(t, state, "Issue mass-i1")
	rebuiltFirst := fixtureByTitle(t, state, "Ticket one")
	require.NotEqual(t, parent.ID, rebuilt.ID)
	require.NotEqual(t, first.ID, rebuiltFirst.ID)
	require.Equal(t, rebuilt.ID, rebuiltFirst.ParentID)
	secondAfter := fixtureByTitle(t, state, "Ticket two")
	require.Equal(t, second.ID, secondAfter.ID)
	require.Equal(t, rebuilt.ID, secondAfter.ParentID)
	assertReportNotes(t, rebuiltFirst, "r1", "r2", "r3")
	f.checkBinding(t, parentKey, rebuilt.ID, "")
	f.checkBinding(t, firstKey, rebuiltFirst.ID, "r3")
	f.checkBinding(t, secondKey, second.ID, "")
	f.checkBinding(t, CandidateKey{Kind: TicketCandidate, ID: fixtureThird}, "", "")
	rerun := f.run(t)
	require.Equal(t, state.Cards, rerun.Cards)
	require.Equal(t, [][]string{
		{"workspace", "get", "fixture", "--output", "json"},
		{"project", "list", "--output", "json"},
		{"project", "get", testProjectID, "--output", "json"},
	}, rerun.Calls[len(state.Calls):])

	t.Run("old card cannot be used even through stale metadata", func(t *testing.T) {
		status, body := corefixture.Request(t, http.MethodPut, f.target, resourcePath(firstKey)+"/meta/multica", f.admin,
			multicaBinding{IssueID: testLegacyCard})
		require.Equal(t, http.StatusNoContent, status, "%s", body)
		const at = "2026-05-01T00:00:00.000000000Z"
		f.patchSource(t, "tickets", fixtureFirst, at, fmt.Sprintf(`{"updatedAt":%q}`, at))
		after := f.run(t, "core_binding")
		require.Equal(t, rerun.Cards, after.Cards)
	})
}
