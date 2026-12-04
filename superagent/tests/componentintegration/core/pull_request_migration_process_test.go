package core_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestPullRequestLegacyProcessUpgrade(t *testing.T) {
	legacyBinary := os.Getenv("SUPERAGENT_V29_CORE")
	if legacyBinary == "" {
		t.Skip("set SUPERAGENT_V29_CORE to the Core binary built from b09c80ef")
	}
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.Executable = legacyBinary
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	first, firstToken := workBoundaryTopic(t, f, p)
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	input := corefixture.TriggerInput("second-legacy-topic")
	corefixture.SetTriggerConversation(&input, "second-legacy-topic")
	message := corefixture.SubmitTriggerInput(t, p, f, input)
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("second-legacy-topic", []string{message.MessageID}, f.Dir))
	second := corefixture.WaitBinding(t, p, "topic", route.Targets[0].TopicID, "ready")
	secondToken := corefixture.RoleToken(t, f, second)
	corefixture.RoleWork[core.Topic](t, p, firstToken, "update_topic", corefixture.PRUpdate("legacy-topic", 1, corefixture.FirstPR))
	corefixture.RoleWork[core.Topic](t, p, secondToken, "update_topic", corefixture.PRUpdate("legacy-peer", 1, corefixture.FirstPR))
	create := corefixture.IssueInput(f.Dir, "legacy-issue")
	create.Start = true
	work := corefixture.RoleWork[core.WorkReceipt](t, p, firstToken, "create_issue", create)
	binding := corefixture.WaitBinding(t, p, "issue", work.SessionBinding.ID, "ready")
	issueToken := corefixture.RoleToken(t, f, binding)
	update := corefixture.PRUpdate("legacy-issue-prs", work.Issue.Revision, corefixture.FirstPR)
	update["pullRequests"] = map[string][]string{"add": {corefixture.FirstPR, corefixture.SecondPR, corefixture.InternalPR}}
	corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "update_issue", update)
	submit := core.ReportRequest{OperationID: "legacy-report", Kind: "progress", Summary: "Report before upgrade", GoalRevision: binding.StartGoalRevision}
	report := corefixture.RoleWork[core.Report](t, p, issueToken, "submit_report", submit)
	corefixture.WaitWorkEvent(t, p, report.EventID, "sent")
	beforeReport := corefixture.ReadRecord[map[string]any](t, p, "issues/"+work.Issue.ID+"/reports/"+report.ID)
	threads := make(map[string]subscribedThread)
	for _, key := range []string{corefixture.FirstPR, corefixture.SecondPR, corefixture.InternalPR} {
		threads[key] = readThread(t, p, key)
	}
	p.Stop(t, false)
	f.Executable = ""

	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	execSQL := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	readText := func(query string, args ...any) string {
		t.Helper()
		var value string
		require.NoError(t, db.QueryRowContext(t.Context(), query, args...).Scan(&value))
		return value
	}
	readLinks := func(table, id string) []core.PullRequest {
		t.Helper()
		var links []core.PullRequest
		require.NoError(t, json.Unmarshal([]byte(readText("SELECT body->'$.pullRequests' FROM "+table+" WHERE id=?", id)), &links))
		return links
	}
	firstLinks := readLinks("topics", first.OwnerID)
	secondLinks := readLinks("topics", second.OwnerID)
	issueLinks := readLinks("issues", work.Issue.ID)
	require.Len(t, firstLinks, 3)
	require.Len(t, secondLinks, 1)
	require.Len(t, issueLinks, 3)
	require.Equal(t, firstLinks[0].CanonicalURL, issueLinks[0].CanonicalURL)
	require.NotEqual(t, firstLinks[0].ID, issueLinks[0].ID)
	require.Equal(t, firstLinks[0].SubscriptionID, issueLinks[0].SubscriptionID)
	require.Equal(t, firstLinks[0].CanonicalURL, secondLinks[0].CanonicalURL)
	require.NotEqual(t, firstLinks[0].SubscriptionID, secondLinks[0].SubscriptionID)
	// The old registration code writes both levels. Remove two parent copies
	// to exercise the recovery of historical Issue-only URLs.
	execSQL("UPDATE topics SET body=json_remove(body,'$.pullRequests[1]','$.pullRequests[1]') WHERE id=?", first.OwnerID)
	firstBody := readText("SELECT body FROM topics WHERE id=?", first.OwnerID)
	issueBody := readText("SELECT body FROM issues WHERE id=?", work.Issue.ID)
	beforeReportJSON := readText("SELECT body->'$.reports' FROM issues WHERE id=?", work.Issue.ID)
	beforeKeys := readText("SELECT report_creations FROM issues WHERE id=?", work.Issue.ID)
	assertV29 := func() {
		t.Helper()
		require.Equal(t, "29", readText("PRAGMA user_version"))
		require.Equal(t, "1", readText("SELECT count(*) FROM sqlite_schema WHERE name='work_pull_requests' AND type='view'"))
		require.Equal(t, firstBody, readText("SELECT body FROM topics WHERE id=?", first.OwnerID))
		require.Equal(t, issueBody, readText("SELECT body FROM issues WHERE id=?", work.Issue.ID))
	}

	execSQL("UPDATE topics SET body=json_set(body,'$.pullRequests[0].subscriptionId','unknown') WHERE id=?", first.OwnerID)
	f.Fails("failed_precondition")
	require.Equal(t, "29", readText("PRAGMA user_version"))
	execSQL("UPDATE topics SET body=? WHERE id=?", firstBody, first.OwnerID)
	assertV29()

	gate := t.TempDir()
	const stage = "pr_migration_before_commit"
	command := exec.CommandContext(t.Context(), corefixture.BuildCoreWithGates(t), "serve", "--config", f.Config)
	command.Env = []string{
		"HOME=" + f.Dir, "PATH=" + f.Dir, corefixture.RaceEnv(),
		"SUPERAGENT_TEST_GATE_DIR=" + gate, "SUPERAGENT_TEST_GATE_STAGE=" + stage,
	}
	require.NoError(t, command.Start())
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})
	waitWorkGate(t, gate, stage)
	assertV29()
	require.NoError(t, command.Process.Kill())
	require.Error(t, command.Wait())
	assertV29()

	topicWant := []core.PullRequest{firstLinks[0]}
	topicWant = append(topicWant, issueLinks[1:]...)
	started := time.Now()
	p = f.Start()
	t.Logf("Core v29 to v%d startup took %s", currentCoreSchemaVersion, time.Since(started))
	for range 2 {
		require.Equal(t, strconv.Itoa(currentCoreSchemaVersion), readText("PRAGMA user_version"))
		require.Equal(t, "0", readText("SELECT count(*) FROM sqlite_schema WHERE name='work_pull_requests'"))
		require.Equal(t, "0", readText(`SELECT count(*) FROM topics,json_each(body,'$.pullRequests') AS link
 WHERE json_type(link.value,'$.sequence') IS NOT NULL OR json_type(link.value,'$.issueId') IS NOT NULL
 OR json_type(link.value,'$.sessionBindingId') IS NOT NULL`))
		require.Equal(t, "ok", readText("PRAGMA integrity_check"))
		require.Equal(t, "0", readText("SELECT count(*) FROM pragma_foreign_key_check"))
		require.Equal(t, beforeKeys, readText("SELECT report_creations FROM issues WHERE id=?", work.Issue.ID))
		require.JSONEq(t, beforeReportJSON, readText("SELECT body->'$.reports' FROM issues WHERE id=?", work.Issue.ID))
		require.Equal(t, beforeReport, corefixture.ReadRecord[map[string]any](t, p, "issues/"+work.Issue.ID+"/reports/"+report.ID))
		replayed := corefixture.RoleWork[core.Report](t, p, issueToken, "submit_report", submit)
		require.Equal(t, report.ID, replayed.ID)
		require.Equal(t, report.EventID, replayed.EventID)
		require.Len(t, corefixture.WorkEvents(t, p, "report_submitted"), 1)
		require.Equal(t, topicWant, corefixture.ReadRecord[core.Topic](t, p, "topics/"+first.OwnerID).PullRequests)
		require.Equal(t, secondLinks, corefixture.ReadRecord[core.Topic](t, p, "topics/"+second.OwnerID).PullRequests)
		require.Equal(t, topicWant, corefixture.RoleWork[core.Topic](t, p, firstToken, "get_topic", map[string][]string{"include": {"pullRequests"}}).PullRequests)
		require.NotContains(t, corefixture.ReadRecord[map[string]any](t, p, "issues/"+work.Issue.ID), "pullRequests")
		for key, thread := range threads {
			require.Equal(t, thread, readThread(t, p, key))
		}
		p.Stop(t, false)
		p = f.Start()
	}
	topic := corefixture.ReadRecord[core.Topic](t, p, "topics/"+first.OwnerID)
	migrated := corefixture.RoleWork[core.Topic](t, p, firstToken, "update_topic", corefixture.PRUpdate("new-link", topic.Revision, corefixture.FirstPRAlias))
	require.Equal(t, first.OwnerID+"-pr4", migrated.PullRequests[3].ID)
}
