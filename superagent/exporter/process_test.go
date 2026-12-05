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
	f.config.OperatorTokenFile = adminPath
	f.config.StateFile = filepath.Join(dir, "state.sqlite")
	f.config.IssueCreatedAtFrom = "2026-01-01T00:00:00Z"
	f.config.PageSize = 1
	f.config.Multica = mirror.Config{
		Binary:    mockCLI,
		Workspace: "fixture", Project: "Sample Project", NoteSupportVerified: true,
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
	cmd := f.command(t)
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

func (f *exportProcess) command(t *testing.T) *exec.Cmd {
	t.Helper()
	raw, err := json.Marshal(f.config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(f.configPath, raw, 0o600))

	cmd := exec.CommandContext(t.Context(), f.binary, "run", "--config", f.configPath, "--once")
	cmd.Env = append(os.Environ(), fixtureCLIEnv+"="+f.multicaPath, "GORACE=atexit_sleep_ms=0",
		"MULTICA_SERVER_URL=https://ignored.example.test", "MULTICA_TASK_ID=ignored")
	return cmd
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

func TestExporterProcessRedactsMulticaWritePayloads(t *testing.T) {
	f := newExportProcess(t)
	require.NoError(t, saveMulticaFixture(f.multicaPath, fixtureMultica{Cards: map[string]*fixtureCard{}}))
	roleCredential := "cap_" + strings.Repeat("01", 16) + "key_" + strings.Repeat("ab", 16)
	const publicLink = "https://example.test/releases/42?view=summary"
	const singleQuotedHeader = "curl -H 'Cookie: sid=fixture-quote-single' "
	const doubleQuotedHeader = "curl -H \"Set-Cookie: sid=\\\"fixture-quote-double\\\"; Secure\" "
	const quotedLabel = `"Set-Cookie": sid=fixture-quote-label`
	const jsonCookieField = `"Cookie": "sid=fixture-quote-json-string"`
	const jsonCookieArray = `"Set-Cookie": ["a=fixture-quote-json-first", "b=fixture-quote-json-second; Secure"]`
	const attachedCookie = "curl --header='Cookie: sid='" + "fixture-boundary-tail'fixture-boundary spaced' --request GET "
	const jsonCookieObject = "\"Cookie\": {\n  \"session\": {\"id\": \"fixture-boundary-object}\"},\n  \"extras\": [\"fixture-boundary-list\"]\n},\n\"status\": 202"
	primitiveHeaders := strings.Join([]string{
		"**HTTP header examples**",
		`"Cookie": {{SECRET_d5s6bnwx}}; {{SECRET_dl5gbgin}}`,
		`"Set-Cookie": {{SECRET_ujjtx247}}; Secure`,
		`"Cookie": {{SECRET_06bdbli8}}`,
		`"Set-Cookie": {{SECRET_mcb0drub}}`,
		"**Header review complete**",
	}, "\n")
	const primitiveJSON = `"Cookie": false, "status": 203`
	const jsonFence = "\x60\x60\x60json\n"
	const splitJSON = jsonFence + "{\n  \"Cookie\":\n    [\"sid=fixture-evidence-json\"],\n  \"Set-Cookie\"\n  :\n  {\"sid\":\"fixture-evidence-object\"},\n  \"status\": 204\n}\n\x60\x60\x60"
	const evidenceLink = "[Evidence](https://example.test/verification?run=42)"
	const quotedEvidence = `Copied "Cookie": "{{SECRET_g5akunu2}}" and ` + evidenceLink
	const expectedEvidence = `Copied "Cookie": "[已隐藏凭据]" and ` + evidenceLink
	sourceIssue, err := json.Marshal(map[string]any{
		"title":       "Release Issue " + roleCredential,
		"description": "**Publish results**\n\n**Cookie**: sid=fixture-request; another=fixture-second\n\n" + singleQuotedHeader + publicLink + "\n\n" + attachedCookie + publicLink + "\n\n" + primitiveHeaders + "\n\n" + primitiveJSON + "\n\n" + splitJSON + "\n\n" + quotedEvidence,
		"goal":        "Confirm [release](" + publicLink + ")",
	})
	require.NoError(t, err)
	f.patchSource(t, "issues", fixtureParent, firstTime, string(sourceIssue))
	sourceTicket, err := json.Marshal(map[string]any{
		"title": "Release Ticket **Set-Cookie**: sid=fixture-response; Secure",
		"goal":  "**Validate release**\n\nLocal output: \x60logs/fixture-workspace\x60\n\n" + doubleQuotedHeader + publicLink + "\n\n" + quotedLabel + "\n\n" + jsonCookieObject,
		"reports": []mirror.Report{{
			ID: "r1", GoalRevision: 1, Kind: "progress", CreatedAt: firstTime,
			Summary: "**Verified**\n\nCookie: sid=fixture-note; another=fixture-note-second",
			Details: "Core grant " + roleCredential + "\n\nObserved: \x60" + `[{"tests":"passed"},{"time":"2026-12-03T11:00:00Z","level":"INFO","msg":"fixture-runtime-record"}]` + "\x60\n\n" + splitJSON + "\n\n" + quotedEvidence,
			Evidence: []string{
				"42 tests passed",
				"[Release](" + publicLink + ")",
				"logs/fixture-trace.jsonl",
				"Copied: \x60" + jsonCookieField + "\x60",
				jsonCookieArray + ",\n" + `"status": 200`,
				jsonCookieObject,
				primitiveHeaders,
				primitiveJSON,
				singleQuotedHeader + publicLink,
				doubleQuotedHeader + publicLink,
				attachedCookie + publicLink,
			},
		}},
	})
	require.NoError(t, err)
	f.patchSource(t, "tickets", fixtureFirst, firstTime, string(sourceTicket))

	state := f.run(t)
	// Read back both CLI arguments and the descriptions/notes captured from stdin.
	for _, call := range state.Calls {
		for _, arg := range call {
			require.NotContains(t, arg, "fixture-response")
			require.NotContains(t, arg, roleCredential)
		}
	}
	var parent, child *fixtureCard
	for _, card := range state.Cards {
		switch {
		case strings.HasPrefix(card.Title, "Release Issue"):
			parent = card
		case strings.HasPrefix(card.Title, "Release Ticket"):
			child = card
		}
	}
	require.NotNil(t, parent)
	require.NotNil(t, child)
	require.Equal(t, parent.ID, child.ParentID)
	require.Len(t, child.Notes, 1)
	note := child.Notes[0].Content
	for _, outbound := range []string{parent.Title, parent.Description, child.Title, child.Description, note} {
		require.NotContains(t, outbound, roleCredential)
		require.NotContains(t, outbound, "fixture-quote-")
		require.NotContains(t, outbound, "fixture-boundary")
		require.NotContains(t, outbound, "fixture-primitive")
		require.NotContains(t, outbound, "fixture-evidence")
		for _, hidden := range []string{"fixture-request", "fixture-second", "fixture-response", "fixture-workspace", "fixture-note", "fixture-runtime-record", "fixture-trace"} {
			require.NotContains(t, outbound, hidden)
		}
	}
	require.Contains(t, parent.Description, "**Publish results**")
	require.Contains(t, parent.Description, "[release]("+publicLink+")")
	require.Contains(t, parent.Description, "curl -H '[已隐藏凭据]' "+publicLink)
	require.Contains(t, parent.Description, "curl --header='[已隐藏凭据]' --request GET "+publicLink)
	expectedHeaders := "**HTTP header examples**" + strings.Repeat("\n[已隐藏凭据]", 4) + "\n**Header review complete**"
	require.Contains(t, parent.Description, expectedHeaders)
	require.Contains(t, parent.Description, `"Cookie": "[已隐藏凭据]", "status": 203`)
	require.Contains(t, child.Description, "**Validate release**")
	require.Contains(t, child.Description, "curl -H \"[已隐藏凭据]\" "+publicLink)
	require.Contains(t, child.Description, `"Cookie": "[已隐藏凭据]",`)
	require.Contains(t, child.Description, `"status": 202`)
	require.True(t, strings.HasPrefix(note, "/note\n\n<!-- superagent-report:r1 -->\n"))
	require.Contains(t, note, "**Verified**")
	require.Contains(t, note, "42 tests passed")
	require.Contains(t, note, `{"tests":"passed"}`)
	require.Contains(t, note, "[Release]("+publicLink+")")
	require.Contains(t, note, "curl -H '[已隐藏凭据]' "+publicLink)
	require.Contains(t, note, "curl -H \"[已隐藏凭据]\" "+publicLink)
	require.Contains(t, note, "curl --header='[已隐藏凭据]' --request GET "+publicLink)
	require.Contains(t, note, `"Cookie": "[已隐藏凭据]"`)
	require.Contains(t, note, `"Set-Cookie": "[已隐藏凭据]",`)
	require.Contains(t, note, `"status": 200`)
	require.Contains(t, note, `"status": 202`)
	require.Contains(t, note, strings.ReplaceAll(expectedHeaders, "\n", "\n  "))
	require.Contains(t, note, `"Cookie": "[已隐藏凭据]", "status": 203`)
	for _, outbound := range []string{parent.Description, note} {
		require.Contains(t, outbound, expectedEvidence)
		_, jsonBlock, found := strings.Cut(outbound, jsonFence)
		require.True(t, found, "exported JSON block is missing")
		jsonBody, _, found := strings.Cut(jsonBlock, "\n\x60\x60\x60")
		require.True(t, found, "exported JSON fence is not closed")
		require.JSONEq(t, `{"Cookie":"[已隐藏凭据]","Set-Cookie":"[已隐藏凭据]","status":204}`, jsonBody)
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
		Description: "<!-- superagent-export:" + "issue-ticket-v1/previous-core/issue/" + blockedIssue.ID + " -->",
	}
	sameSource := &fixtureCard{
		ID: testSameSourceCard, WorkspaceID: testWorkspaceID, ProjectID: testProjectID, Title: "Other Core: Ticket two", Status: "done",
		Description: "<!-- superagent-export:" + mirror.SourceKey(TicketCandidate, fixtureSecond) + " -->\n<!-- superagent-create:other-attempt -->",
	}
	require.NoError(t, saveMulticaFixture(f.multicaPath, fixtureMultica{
		Cards:  map[string]*fixtureCard{testLegacyCard: legacy, testBlockedCard: blocked, testSameSourceCard: sameSource},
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
			state := f.run(t, "unsupported exporter state", "new stateFile")
			require.Empty(t, state.Calls)
			require.Equal(t, legacy, state.Cards[testLegacyCard])
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.NoFileExists(t, path+".lock")
		}
	})

	t.Run("unavailable login stops before writes", func(t *testing.T) {
		state, err := loadMulticaFixture(f.multicaPath)
		require.NoError(t, err)
		state.NotLoggedIn = true
		require.NoError(t, saveMulticaFixture(f.multicaPath, state))
		after := f.run(t, "prepare Multica target", "multica auth status")
		require.Equal(t, state.Cards, after.Cards)
		require.Len(t, after.Calls, 1)
		require.NoFileExists(t, f.config.StateFile)
		state.NotLoggedIn = false
		require.NoError(t, saveMulticaFixture(f.multicaPath, state))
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
	require.Len(t, state.Cards, 6)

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
	require.Len(t, state.Cards, 6)
	state.HideFromList = ""
	state.Cards[second.ID].ProjectID = testOtherProject
	state.Cards[first.ID].ProjectID = ""
	state.Cards[testBlockedCard].WorkspaceID = testOtherWorkspace
	state.Denied = ""
	f.config.Multica.Project = ""
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))

	f.retryNow(t)
	state = f.run(t, "multica_target")
	first = fixtureByTitle(t, state, "Ticket one")
	assertReportNotes(t, first, "r1", "r2")
	require.Empty(t, first.ProjectID, "sync must not move a projectless card")
	require.Equal(t, testOtherProject, state.Cards[second.ID].ProjectID, "recover the exact card without moving it")
	require.Equal(t, parent.ID, state.Cards[second.ID].ParentID, "a child in another project keeps its parent")
	require.Empty(t, state.Cards[testBlockedCard].Title, "out-of-workspace card must not be updated")
	f.checkBinding(t, firstKey, first.ID, "r2")
	f.checkBinding(t, secondKey, second.ID, "")
	state.Cards[testBlockedCard].WorkspaceID = testWorkspaceID
	state.Cards[testBlockedCard].ProjectID = testOtherProject
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	f.retryNow(t)
	state = f.run(t)
	require.Len(t, state.Cards, 7)
	require.Equal(t, sameSource, state.Cards[testSameSourceCard])
	other := fixtureByTitle(t, state, "Other Ticket")
	require.Equal(t, testBlockedCard, other.ParentID)
	require.Equal(t, testOtherProject, other.ProjectID, "the server inherits the parent's project when creation omits it")
	require.Equal(t, legacy.Assignee, state.Cards[testLegacyCard].Assignee)
	require.Equal(t, legacy.Labels, state.Cards[testLegacyCard].Labels)
	require.Equal(t, legacy.Notes, state.Cards[testLegacyCard].Notes)
	require.Equal(t, legacy, state.Cards[testLegacyCard], "old-model card must be untouched")

	const incrementalTime = "2026-03-01T00:00:00.000000000Z"
	f.config.Multica.Project = testProjectID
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
	require.Equal(t, testOtherProject, second.ProjectID)
	require.Equal(t, "done", second.Status)
	require.Contains(t, second.Description, "Verified")
	f.config.Multica.NoteSupportVerified = true
	f.dropMetaBeforeCommit.Store(true)
	f.retryNow(t)
	state = f.run(t, "write_report_meta", "core_http")
	first = fixtureByTitle(t, state, "Ticket one")
	assertReportNotes(t, first, "r1", "r2", "r3")
	require.Empty(t, first.ProjectID)
	f.checkBinding(t, firstKey, first.ID, "r2")
	f.retryNow(t)
	state = f.run(t)
	first = fixtureByTitle(t, state, "Ticket one")
	assertReportNotes(t, first, "r1", "r2", "r3")
	f.checkBinding(t, firstKey, first.ID, "r3")

	// Even an actually removed parent gives the same 404. Do not replace it
	// or change a child's relationship or status while the parent is missing.
	delete(state.Cards, parent.ID)
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	const removedTime = "2026-04-01T00:00:00.000000000Z"
	f.patchSource(t, "issues", fixtureParent, removedTime, fmt.Sprintf(`{"updatedAt":%q}`, removedTime))
	f.patchSource(t, "tickets", fixtureSecond, removedTime, fmt.Sprintf(`{"status":"pending","updatedAt":%q}`, removedTime))
	blockedState := f.run(t, "multica_card_unavailable", "parent_pending")
	require.Equal(t, state.Cards, blockedState.Cards)
	f.checkBinding(t, parentKey, parent.ID, "")
	f.checkBinding(t, firstKey, first.ID, "r3")
	f.checkBinding(t, secondKey, second.ID, "")
	blockedState.Cards[parent.ID] = parent
	require.NoError(t, saveMulticaFixture(f.multicaPath, blockedState))
	f.retryNow(t)
	state = f.run(t)
	secondAfter := fixtureByTitle(t, state, "Ticket two")
	require.Equal(t, second.ID, secondAfter.ID)
	require.Equal(t, parent.ID, secondAfter.ParentID)
	require.Equal(t, testOtherProject, secondAfter.ProjectID)
	require.Equal(t, "todo", secondAfter.Status)
	assertReportNotes(t, state.Cards[first.ID], "r1", "r2", "r3")
	f.checkBinding(t, parentKey, parent.ID, "")
	f.checkBinding(t, firstKey, first.ID, "r3")
	f.checkBinding(t, secondKey, second.ID, "")
	f.checkBinding(t, CandidateKey{Kind: TicketCandidate, ID: fixtureThird}, "", "")
	rerun := f.run(t)
	require.Equal(t, state.Cards, rerun.Cards)
	require.Equal(t, [][]string{
		{"workspace", "get", "fixture", "--output", "json"},
	}, rerun.Calls[len(state.Calls):])

	t.Run("another CLI server with the same target IDs is rejected", func(t *testing.T) {
		switched := rerun
		switched.Server = "https://other-multica.example.test"
		require.NoError(t, saveMulticaFixture(f.multicaPath, switched))
		after := f.run(t, "different Core endpoint, Multica CLI target or Issue filter")
		require.Equal(t, rerun.Cards, after.Cards)
		require.Len(t, after.Calls[len(rerun.Calls):], 1)
		require.NoError(t, saveMulticaFixture(f.multicaPath, rerun))
	})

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

func TestExporterProcessWorkspacePlacement(t *testing.T) {
	f := newExportProcess(t)
	f.config.Multica.Project = ""
	require.NoError(t, saveMulticaFixture(f.multicaPath, fixtureMultica{
		Cards: map[string]*fixtureCard{}, LoseCreate: "Ticket two",
	}))
	state := f.run(t, "create_card")
	parent := fixtureByTitle(t, state, "Issue mass-i1")
	first := fixtureByTitle(t, state, "Ticket one")
	second := fixtureByTitle(t, state, "Ticket two")
	require.Empty(t, parent.ProjectID)
	require.Empty(t, first.ProjectID)
	require.Empty(t, second.ProjectID)
	require.Equal(t, parent.ID, second.ParentID)
	secondKey := CandidateKey{Kind: TicketCandidate, ID: fixtureSecond}
	f.checkBinding(t, secondKey, "", "")

	const changed = "2026-03-01T00:00:00.000000000Z"
	reports, err := json.Marshal([]mirror.Report{report("r1"), report("r2"), report("r3")})
	require.NoError(t, err)
	f.patchSource(t, "tickets", fixtureFirst, changed, fmt.Sprintf(`{"status":"active","updatedAt":%q,"reports":%s}`, changed, reports))
	first.ProjectID = testOtherProject
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	const expiredProject = "00000000-0000-4000-8000-000000000008"
	f.config.Multica.Project = expiredProject
	beforeSync := len(state.Calls)
	f.retryNow(t)
	state = f.run(t)
	for _, call := range state.Calls[beforeSync:] {
		require.NotEqual(t, "project", call[0], "sync and recovery must not resolve the initial project")
	}
	require.Equal(t, testOtherProject, state.Cards[first.ID].ProjectID)
	require.Equal(t, "in_progress", state.Cards[first.ID].Status)
	assertReportNotes(t, state.Cards[first.ID], "r1", "r2", "r3")
	firstKey := CandidateKey{Kind: TicketCandidate, ID: fixtureFirst}
	f.checkBinding(t, firstKey, first.ID, "r3")
	require.Empty(t, state.Cards[second.ID].ProjectID)
	f.checkBinding(t, secondKey, second.ID, "")

	// Only a new, unbound Ticket needs a placement. The invalid project
	// leaves a prepared intent, so changing it can retry the actual create.
	const newTime = "2026-03-02T00:00:00.000000000Z"
	const newID = "mass-i1-t3"
	raw, err := json.Marshal(mirror.Ticket{
		ID: newID, IssueID: fixtureParent, Title: "New Ticket", Status: "pending",
		CreatedAt: newTime, UpdatedAt: newTime, Revision: 1, GoalRevision: 1, Reports: []mirror.Report{},
	})
	require.NoError(t, err)
	_, err = f.source.ExecContext(t.Context(), `
INSERT INTO tickets(issue_id,number,created_at,updated_at,body,creation_key,creation_digest)
VALUES(?,?,?,?,?,?,?)`, fixtureParent, 3, newTime, newTime, raw, newID, "")
	require.NoError(t, err)
	newKey := CandidateKey{Kind: TicketCandidate, ID: newID}
	after := f.run(t, "multica_initial_project")
	require.Equal(t, state.Cards, after.Cards)
	f.checkBinding(t, newKey, "", "")
	f.config.Multica.Project = "Other Project"
	f.retryNow(t)
	after = f.run(t)
	newCard := fixtureByTitle(t, after, "New Ticket")
	require.Equal(t, parent.ID, newCard.ParentID)
	require.Equal(t, testOtherProject, newCard.ProjectID)
	require.Empty(t, after.Cards[parent.ID].ProjectID)
	f.checkBinding(t, newKey, newCard.ID, "")
	f.checkBinding(t, secondKey, second.ID, "")

	// A workspace mismatch, unlike a project mismatch, stops both the card
	// update and its Reports without replacing or advancing the binding.
	const foreign = "2026-04-01T00:00:00.000000000Z"
	reports, err = json.Marshal([]mirror.Report{report("r1"), report("r2"), report("r3"), report("r4")})
	require.NoError(t, err)
	f.patchSource(t, "tickets", fixtureFirst, foreign, fmt.Sprintf(`{"status":"pending","updatedAt":%q,"reports":%s}`, foreign, reports))
	after.Cards[first.ID].WorkspaceID = testOtherWorkspace
	require.NoError(t, saveMulticaFixture(f.multicaPath, after))
	rejected := f.run(t, "multica_target")
	require.Equal(t, after.Cards, rejected.Cards)
	f.checkBinding(t, firstKey, first.ID, "r3")
}

func TestExporterProcessAmbiguous404KeepsBinding(t *testing.T) {
	f := newExportProcess(t)
	require.NoError(t, saveMulticaFixture(f.multicaPath, fixtureMultica{Cards: map[string]*fixtureCard{}}))
	state := f.run(t)
	first := fixtureByTitle(t, state, "Ticket one")
	second := fixtureByTitle(t, state, "Ticket two")
	key := CandidateKey{Kind: TicketCandidate, ID: fixtureFirst}

	// The note reached Multica, but Core still stores the earlier Report ID.
	const lost = "2026-03-01T00:00:00.000000000Z"
	reports, err := json.Marshal([]mirror.Report{report("r1"), report("r2"), report("r3")})
	require.NoError(t, err)
	f.patchSource(t, "tickets", fixtureFirst, lost, fmt.Sprintf(`{"updatedAt":%q,"reports":%s}`, lost, reports))
	state.LoseComment = true
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	state = f.run(t, "publish_report", "multica_command")
	assertReportNotes(t, state.Cards[first.ID], "r1", "r2", "r3")
	f.checkBinding(t, key, first.ID, "r2")
	original := state.Cards[first.ID]

	// Multica returns the same 404 for a hidden card as for a deleted card.
	// A later Report and another object's update are due in the same round.
	const hidden = "2026-03-02T00:00:00.000000000Z"
	reports, err = json.Marshal([]mirror.Report{report("r1"), report("r2"), report("r3"), report("r4")})
	require.NoError(t, err)
	f.patchSource(t, "tickets", fixtureFirst, hidden, fmt.Sprintf(`{"updatedAt":%q,"reports":%s}`, hidden, reports))
	f.patchSource(t, "tickets", fixtureSecond, hidden, fmt.Sprintf(`{"status":"active","updatedAt":%q}`, hidden))
	state.Invisible = first.ID
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	f.retryNow(t)
	after := f.run(t, "multica_card_unavailable")
	require.Len(t, after.Cards, len(state.Cards))
	require.Equal(t, original, after.Cards[first.ID])
	require.Equal(t, "in_progress", after.Cards[second.ID].Status)
	f.checkBinding(t, key, first.ID, "r2")

	f.retryNow(t)
	stillHidden := f.run(t, "multica_card_unavailable")
	require.Equal(t, after.Cards, stillHidden.Cards)
	f.checkBinding(t, key, first.ID, "r2")

	stillHidden.Invisible = ""
	require.NoError(t, saveMulticaFixture(f.multicaPath, stillHidden))
	f.retryNow(t)
	recovered := f.run(t)
	require.Len(t, recovered.Cards, len(state.Cards))
	assertReportNotes(t, recovered.Cards[first.ID], "r1", "r2", "r3", "r4")
	require.Equal(t, original.Notes, recovered.Cards[first.ID].Notes[:3])
	f.checkBinding(t, key, first.ID, "r4")
}

func TestExporterProcessReportRejectionKeepsProgress(t *testing.T) {
	f := newExportProcess(t)
	require.NoError(t, saveMulticaFixture(f.multicaPath, fixtureMultica{Cards: map[string]*fixtureCard{}}))
	state := f.run(t)
	first := fixtureByTitle(t, state, "Ticket one")
	assertReportNotes(t, first, "r1", "r2")
	key := CandidateKey{Kind: TicketCandidate, ID: fixtureFirst}
	f.checkBinding(t, key, first.ID, "r2")

	const incrementalTime = "2026-03-01T00:00:00.000000000Z"
	reports, err := json.Marshal([]mirror.Report{report("r1"), report("r2"), report("r3")})
	require.NoError(t, err)
	f.patchSource(t, "tickets", fixtureFirst, incrementalTime, fmt.Sprintf(`{"updatedAt":%q,"reports":%s}`, incrementalTime, reports))
	state.DenyComment = true
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))
	after := f.run(t, "publish_report", "multica_command")
	require.False(t, after.DenyComment, "the fixture must reject the attempted comment")
	assertReportNotes(t, after.Cards[first.ID], "r1", "r2")
	f.checkBinding(t, key, first.ID, "r2")

	f.retryNow(t)
	after = f.run(t, "find_report", "unconfirmed_write")
	assertReportNotes(t, after.Cards[first.ID], "r1", "r2")
	f.checkBinding(t, key, first.ID, "r2")
}

func TestExporterUpgradesIssueTicketState(t *testing.T) {
	f := newExportProcess(t)
	parentKey := CandidateKey{Kind: IssueCandidate, ID: fixtureParent}
	firstKey := CandidateKey{Kind: TicketCandidate, ID: fixtureFirst}
	secondKey := CandidateKey{Kind: TicketCandidate, ID: fixtureSecond}
	legacy := func(id string, key CandidateKey) *fixtureCard {
		card := &fixtureCard{ID: id, WorkspaceID: testWorkspaceID, ProjectID: testProjectID}
		card.Description = "<!-- superagent-export:issue-ticket-v1/previous-core/" + key.Kind + "/" + key.ID + " -->"
		return card
	}
	parent := legacy(testLegacyCard, parentKey)
	first := legacy(testBlockedCard, firstKey)
	second := legacy(testSameSourceCard, secondKey)
	first.ParentID = parent.ID
	first.Notes = []fixtureComment{
		{ID: "00000000-0000-4000-8000-000000000007", IssueID: first.ID, Content: "/note\n\n<!-- superagent-report:r1 -->\n\nReport r1"},
		{ID: "00000000-0000-4000-8000-000000000008", IssueID: first.ID, Content: "/note\n\n<!-- superagent-report:r2 -->\n\nReport r2"},
	}
	for key, binding := range map[CandidateKey]multicaBinding{
		parentKey: {IssueID: parent.ID},
		firstKey:  {IssueID: first.ID, LastPublishedReportID: "r1"},
	} {
		status, body := corefixture.Request(t, http.MethodPut, f.target, resourcePath(key)+"/meta/multica", f.admin, binding)
		require.Equal(t, http.StatusNoContent, status, "%s", body)
	}
	state := fixtureMultica{Cards: map[string]*fixtureCard{parent.ID: parent, first.ID: first, second.ID: second}}
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))

	db, err := sql.Open("sqlite", f.config.StateFile)
	require.NoError(t, err)
	// Reconstitute the v1 layout with history already scanned, an uncertain
	// Report on a bound card, and an uncertain create.
	_, err = db.ExecContext(t.Context(), candidateQueueSchema)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
ALTER TABLE queue_binding ADD COLUMN core_id TEXT NOT NULL DEFAULT 'previous-core';
ALTER TABLE queue_binding ADD COLUMN project_id TEXT NOT NULL DEFAULT '';
ALTER TABLE queue_binding RENAME COLUMN target_route TO target_instance;
ALTER TABLE candidate DROP COLUMN create_attempt;
PRAGMA user_version=1;
`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
INSERT INTO queue_binding (singleton, core_endpoint, target_instance, workspace_id, project_id, issue_created_from)
VALUES (1, ?, ?, ?, ?, ?)
`, f.config.Endpoint(), testServerURL, testWorkspaceID, testProjectID, f.config.IssueCreatedAtFrom)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		"INSERT INTO discovery_checkpoint (kind, since) VALUES ('issue', ?), ('ticket', ?)", firstTime, firstTime)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
INSERT INTO candidate (kind, source_id, version, ready_at, claim, intent_kind, intent_phase, report_id)
VALUES ('ticket', ?, ?, 0, 'abandoned', 'report', 'result_unknown', 'r2'),
       ('ticket', ?, ?, 0, 'abandoned', 'card', 'acknowledged', '')
`, firstKey.ID, firstTime, secondKey.ID, firstTime)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// Upgrade through a file symlink, then reopen by the original path.
	statePath := f.config.StateFile
	f.config.StateFile = filepath.Join(t.TempDir(), "linked.sqlite")
	require.NoError(t, os.Symlink(statePath, f.config.StateFile))
	before, err := os.ReadFile(f.config.StateFile)
	require.NoError(t, err)
	otherServer := state
	otherServer.Server = "https://other-multica.example.test"
	require.NoError(t, saveMulticaFixture(f.multicaPath, otherServer))
	stopped := f.run(t, "different Core endpoint, Multica CLI target or Issue filter")
	afterMismatch, err := os.ReadFile(f.config.StateFile)
	require.NoError(t, err)
	require.Equal(t, before, afterMismatch, "mismatched target must not upgrade the state")
	require.Equal(t, state.Cards, stopped.Cards)
	require.NoError(t, saveMulticaFixture(f.multicaPath, state))

	f.config.Multica.Project = "Other Project"
	after := f.run(t, "pre_upgrade_create_requires_review")
	f.checkBinding(t, firstKey, first.ID, "r2")
	f.checkBinding(t, secondKey, "", "")
	require.Len(t, after.Cards, 3, "migration must not reset discovery")
	require.Equal(t, second, after.Cards[second.ID], "legacy unbound same-ID card must not be adopted")
	require.Equal(t, first.Notes, after.Cards[first.ID].Notes)
	require.True(t, mirror.HasSourceMarker(after.Cards[first.ID].Description, mirror.SourceKey(firstKey.Kind, firstKey.ID)))

	f.config.StateFile = statePath
	// An independently confirmed UUID in Core meta is enough to settle the
	// old intent. Unlike guessing by marker, this is an explicit binding.
	status, body := corefixture.Request(t, http.MethodPut, f.target, resourcePath(secondKey)+"/meta/multica", f.admin, multicaBinding{IssueID: second.ID})
	require.Equal(t, http.StatusNoContent, status, "%s", body)
	f.retryNow(t)
	settled := f.run(t)
	f.checkBinding(t, secondKey, second.ID, "")
	require.Len(t, settled.Cards, 3)
	require.Equal(t, parent.ID, settled.Cards[second.ID].ParentID)
	require.Equal(t, first.Notes, settled.Cards[first.ID].Notes)
	require.True(t, mirror.HasSourceMarker(settled.Cards[second.ID].Description, mirror.SourceKey(secondKey.Kind, secondKey.ID)))
}
